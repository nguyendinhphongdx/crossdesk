// Package agent is the long-running app on every device: it discovers peers,
// keeps the shared group configuration in sync, and switches this device
// between host (sharing its keyboard/mouse), client and idle.
package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"crossdesk/internal/capture"
	"crossdesk/internal/client"
	"crossdesk/internal/clipboard"
	"crossdesk/internal/inject"
	"crossdesk/internal/latency"
	"crossdesk/internal/server"
)

const (
	InputPort     = 24800
	DiscoveryPort = 24802
)

type Agent struct {
	version   string
	shareClip atomic.Bool
	mu        sync.Mutex
	cfg       *Config
	key       []byte
	peers     map[string]*peer
	inj       inject.Injector
	srv       *server.Server

	captureRunning bool
	captureErr     string

	cli       *client.Client
	cliTarget string
	revCli    *client.Client // session the host opened to us over a manual link

	links     map[*link]struct{}
	linkState map[string]LinkInfo
	dialing   map[string]bool
	reversing map[string]bool
	linkPort  int
	inputPort int
	netIssue  *NetIssue

	udp     *net.UDPConn
	changed chan struct{}
}

var runtimeGOOS = runtime.GOOS

func New(version string) (*Agent, error) {
	cfg := loadConfig()
	if err := cfg.save(); err != nil {
		log.Printf("cannot save config: %v", err)
	}
	inj, err := inject.New()
	if err != nil {
		return nil, err
	}
	a := &Agent{version: version, cfg: cfg, key: groupKey(cfg.Password), peers: map[string]*peer{}, inj: inj, changed: make(chan struct{}, 1)}
	a.initLinks(LinkPort)
	a.shareClip.Store(cfg.ShareClipboard)
	a.srv = server.New(server.Config{SelfID: cfg.ID, Password: cfg.Password, Speed: cfg.Speed},
		server.Platform{Freeze: capture.Freeze, Warp: capture.Warp, Bounds: capture.ScreenBounds,
			Clip: clipboard.System, ClipEnabled: a.clipboardOn})
	a.srv.SetLayout(cfg.Shared.Layout)
	return a, nil
}

// Run starts networking and blocks.
func (a *Agent) Run() error {
	ln, err := net.Listen("tcp", ":"+strconv.Itoa(a.inputPort))
	if err != nil {
		return fmt.Errorf("port %d is busy (is another copy running?): %w", InputPort, err)
	}
	go a.srv.Serve(ln)

	udp, err := net.ListenUDP("udp4", &net.UDPAddr{Port: DiscoveryPort})
	if err != nil {
		return fmt.Errorf("discovery port %d: %w", DiscoveryPort, err)
	}
	a.udp = udp
	go a.receiveBeacons()

	lln, err := net.Listen("tcp", ":"+strconv.Itoa(a.linkPort))
	if err != nil {
		log.Printf("manual links unavailable: port %d: %v", a.linkPort, err)
	} else {
		go a.listenLinks(lln)
	}
	go a.dialLinks()
	go a.watchNetwork()

	log.Printf("device %s (%s) ready", a.cfg.Name, a.cfg.ID)
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		a.reconcile()
		a.sendBeacon()
		select {
		case <-t.C:
		case <-a.changed:
		}
	}
}

func (a *Agent) poke() {
	select {
	case a.changed <- struct{}{}:
	default:
	}
}

func (a *Agent) role() string {
	switch {
	case a.cfg.Shared.Host == a.cfg.ID:
		return "host"
	case a.cfg.Shared.Host != "":
		return "client"
	}
	return "idle"
}

func (a *Agent) initLinks(port int) {
	a.links = map[*link]struct{}{}
	a.linkState = map[string]LinkInfo{}
	a.dialing = map[string]bool{}
	a.reversing = map[string]bool{}
	a.linkPort = port
	if a.inputPort == 0 {
		a.inputPort = InputPort
	}
}

// clientConnectedLocked: our input session with the host is up (dialed by
// us, or opened by the host over a manual link).
func (a *Agent) clientConnectedLocked() bool {
	return (a.cli != nil && a.cli.Connected()) || (a.revCli != nil && a.revCli.Connected())
}

func (a *Agent) beaconBytes() []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	scr := a.inj.Screen()
	b := Beacon{App: beaconApp, ID: a.cfg.ID, Name: a.cfg.Name, OS: runtime.GOOS, Port: InputPort,
		W: scr.W, H: scr.H, Role: a.role(), Time: time.Now().Unix(), Connected: a.clientConnectedLocked()}
	b.Port = a.inputPort
	if a.key != nil {
		sh := a.cfg.Shared.clone()
		b.Shared = &sh
	}
	raw, _ := json.Marshal(b.sign(a.key))
	return raw
}

func (a *Agent) sendBeacon() {
	raw := a.beaconBytes()
	if a.udp != nil {
		for _, addr := range broadcastAddrs(DiscoveryPort) {
			a.udp.WriteToUDP(raw, addr)
		}
	}
	a.mu.Lock()
	for l := range a.links {
		go a.sendLinkBeacon(l, raw)
	}
	a.mu.Unlock()
}

func (a *Agent) receiveBeacons() {
	buf := make([]byte, 64*1024)
	for {
		n, from, err := a.udp.ReadFromUDP(buf)
		if err != nil {
			log.Printf("discovery: %v", err)
			return
		}
		var b Beacon
		if json.Unmarshal(buf[:n], &b) != nil || b.App != beaconApp || b.ID == "" {
			continue
		}
		a.handleBeacon(b, from.IP)
	}
}

// handleBeacon records a peer seen via UDP broadcast or a manual link.
func (a *Agent) handleBeacon(b Beacon, ip net.IP) {
	{
		a.mu.Lock()
		if b.ID == a.cfg.ID {
			a.mu.Unlock()
			return
		}
		trusted := b.verify(a.key)
		p := a.peers[b.ID]
		isNew := p == nil
		if isNew {
			p = &peer{}
			a.peers[b.ID] = p
		}
		p.Beacon, p.IP, p.LastSeen, p.Trusted = b, ip, time.Now(), trusted
		adopted := false
		if trusted && b.Shared != nil && b.Shared.newerThan(a.cfg.Shared) {
			a.cfg.Shared = b.Shared.clone()
			a.cfg.save()
			adopted = true
		}
		a.mu.Unlock()
		if isNew {
			log.Printf("found %s (%s, %s) trusted=%v", b.Name, b.OS, ip, trusted)
		}
		if adopted {
			log.Printf("adopted group config #%d from %s (host=%s)", b.Shared.Epoch, b.Name, b.Shared.Host)
			a.poke()
		}
	}
}

// reconcile makes this device's running role match the shared config.
const (
	hideOfflineAfter   = time.Minute
	forgetOfflineAfter = 10 * time.Minute
)

func (a *Agent) reconcile() {
	a.mu.Lock()
	defer a.mu.Unlock()
	sh := &a.cfg.Shared
	for id, p := range a.peers {
		if time.Since(p.LastSeen) > forgetOfflineAfter && id != sh.Host {
			delete(a.peers, id)
		}
	}
	a.srv.SetLayout(sh.Layout)

	if sh.Host == a.cfg.ID && a.cfg.Password != "" {
		a.stopClientLocked()
		a.stopReverseLocked()
		a.autoPlaceLocked()
		a.srv.SetActive(true)
		a.startCaptureLocked()
		a.reverseDialLocked()
		return
	}
	a.srv.SetActive(false)
	if sh.Host == "" {
		a.stopReverseLocked()
	}

	// A host that reaches us through a link it opened cannot be dialed: it
	// opens the input session to us instead (see acceptReverse).
	var target string
	if p := a.peers[sh.Host]; p != nil && p.Trusted && p.online() && !a.incomingLinkFromLocked(sh.Host) {
		target = net.JoinHostPort(p.IP.String(), strconv.Itoa(p.Port))
	}
	if target != a.cliTarget {
		a.stopClientLocked()
		if target != "" {
			swap := a.cfg.SwapCmdCtrl && (p0(a.peers[sh.Host]).OS == "darwin") != (runtime.GOOS == "darwin")
			a.cli = client.Start(client.Config{Server: target, Password: a.cfg.Password, ID: a.cfg.ID, Name: a.cfg.Name, SwapCmdCtrl: swap,
				Clip: clipboard.System, ClipEnabled: a.clipboardOn}, a.inj)
			a.cliTarget = target
			log.Printf("following host %s at %s (swap Cmd/Ctrl: %v)", a.peers[sh.Host].Name, target, swap)
		}
	}
}

func p0(p *peer) peer {
	if p == nil {
		return peer{}
	}
	return *p
}

func (a *Agent) stopReverseLocked() {
	if a.revCli != nil {
		go a.revCli.Stop()
		a.revCli = nil
	}
}

func (a *Agent) stopClientLocked() {
	if a.cli != nil {
		c := a.cli
		a.cli, a.cliTarget = nil, ""
		go c.Stop()
	}
}

// autoPlaceLocked puts trusted devices that are not on the layout yet next to
// the host, so a fresh setup works without touching the layout editor.
func (a *Agent) autoPlaceLocked() {
	sh := &a.cfg.Shared
	changed := false
	if _, ok := sh.Layout[a.cfg.ID]; !ok {
		sh.Layout[a.cfg.ID] = server.Cell{}
		changed = true
	}
	home := sh.Layout[a.cfg.ID]
	used := map[server.Cell]bool{}
	for _, c := range sh.Layout {
		used[c] = true
	}
	ids := make([]string, 0, len(a.peers))
	for id, p := range a.peers {
		if _, placed := sh.Layout[id]; !placed && p.Trusted && p.online() {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		for _, dx := range []int{1, -1, 2, -2, 3, -3} {
			c := server.Cell{X: home.X + dx, Y: home.Y}
			if !used[c] {
				sh.Layout[id], used[c], changed = c, true, true
				log.Printf("placed %s at %v", a.peers[id].Name, c)
				break
			}
		}
	}
	if changed {
		a.bumpLocked()
	}
}

func (a *Agent) bumpLocked() {
	sh := &a.cfg.Shared
	max := sh.Epoch
	for _, p := range a.peers {
		if p.Trusted && p.Shared != nil && p.Shared.Epoch > max {
			max = p.Shared.Epoch
		}
	}
	sh.Epoch, sh.Author = max+1, a.cfg.ID
	a.srv.SetLayout(sh.Layout)
	a.cfg.save()
}

func (a *Agent) startCaptureLocked() {
	if a.captureRunning {
		return
	}
	if !capture.Trusted(false) {
		a.captureErr = "missing-permission"
		return
	}
	a.captureRunning, a.captureErr = true, ""
	go func() {
		err := capture.Run(a.srv.Handle)
		a.mu.Lock()
		a.captureRunning = false
		if err != nil {
			a.captureErr = err.Error()
			log.Printf("capture: %v", err)
		}
		a.mu.Unlock()
	}()
}

// ---- API used by the UI ----

type DeviceInfo struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	OS        string         `json:"os"`
	IP        string         `json:"ip,omitempty"`
	Self      bool           `json:"self"`
	Online    bool           `json:"online"`
	Trusted   bool           `json:"trusted"`
	Role      string         `json:"role"`
	Connected bool           `json:"connected"`
	W         int32          `json:"w"`
	H         int32          `json:"h"`
	Cell      *server.Cell   `json:"cell,omitempty"`
	Latency   *latency.Stats `json:"latency,omitempty"`
}

type Status struct {
	Self          DeviceInfo   `json:"self"`
	HasPassword   bool         `json:"hasPassword"`
	Host          string       `json:"host"`
	Devices       []DeviceInfo `json:"devices"`
	CaptureError  string       `json:"captureError,omitempty"`
	PermissionOK  bool         `json:"permissionOK"`
	Version       string       `json:"version"`
	ClientError   string       `json:"clientError,omitempty"`
	SwapCmdCtrl   bool         `json:"swapCmdCtrl"`
	ShareClip     bool         `json:"shareClipboard"`
	ClipProblem   string       `json:"clipboardProblem,omitempty"`
	ManualPeers   []string     `json:"manualPeers"`
	Links         []LinkInfo   `json:"links"`
	LocalIPs      []string     `json:"localIPs"`
	Speed         float64      `json:"speed"`
	ConnectedToMe []string     `json:"connectedToMe"`
	NetIssue      *NetIssue    `json:"netIssue,omitempty"`
}

func (a *Agent) Status() Status {
	a.mu.Lock()
	defer a.mu.Unlock()
	sh := a.cfg.Shared
	cell := func(id string) *server.Cell {
		if c, ok := sh.Layout[id]; ok {
			return &c
		}
		return nil
	}
	scr := a.inj.Screen()
	self := DeviceInfo{ID: a.cfg.ID, Name: a.cfg.Name, OS: runtime.GOOS, Self: true, Online: true, Trusted: a.key != nil,
		Role: a.role(), W: scr.W, H: scr.H, Cell: cell(a.cfg.ID)}
	self.Connected = a.clientConnectedLocked()
	st := Status{Self: self, HasPassword: a.cfg.Password != "", Host: sh.Host, CaptureError: a.captureErr,
		SwapCmdCtrl: a.cfg.SwapCmdCtrl, Speed: a.cfg.Speed, ConnectedToMe: a.srv.Connected(),
		ShareClip: a.cfg.ShareClipboard, ClipProblem: clipboard.Problem(),
		PermissionOK: capture.Trusted(false), Version: a.version}
	if a.cli != nil {
		st.ClientError = a.cli.LastError()
	}
	st.ManualPeers = append([]string{}, a.cfg.ManualPeers...)
	st.LocalIPs = LocalIPs()
	for _, addr := range a.cfg.ManualPeers {
		info, ok := a.linkState[addr]
		if !ok {
			info = LinkInfo{Addr: addr, State: "connecting"}
		}
		for l := range a.links {
			if l.outgoing && l.addr == addr {
				info.State, info.Error = "connected", ""
				if p := a.peers[l.peerID]; p != nil {
					info.Peer = p.Name
				}
			}
		}
		st.Links = append(st.Links, info)
	}
	st.Devices = append(st.Devices, self)
	st.NetIssue = a.netIssue
	latencies := a.latenciesLocked()
	for id, p := range a.peers {
		// Devices gone for a while (e.g. reinstalled with a new ID) are hidden,
		// unless they still matter: the host or a screen on the layout.
		if !p.online() && time.Since(p.LastSeen) > hideOfflineAfter && id != sh.Host && cell(id) == nil {
			continue
		}
		role := "idle"
		if p.Trusted {
			role = p.Role
		}
		var lat *latency.Stats
		if s, ok := latencies[id]; ok {
			lat = &s
		}
		st.Devices = append(st.Devices, DeviceInfo{ID: id, Latency: lat, Name: p.Name, OS: p.OS, IP: p.IP.String(), Online: p.online(),
			Trusted: p.Trusted, Role: role, Connected: p.Connected, W: p.W, H: p.H, Cell: cell(id)})
	}
	sort.Slice(st.Devices[1:], func(i, j int) bool { return st.Devices[1+i].Name < st.Devices[1+j].Name })
	return st
}

func (a *Agent) SetPassword(pw string) error {
	if len(pw) < 4 {
		return errors.New("mật khẩu cần ít nhất 4 ký tự")
	}
	a.mu.Lock()
	a.cfg.Password = pw
	a.key = groupKey(pw)
	a.srv.SetPassword(pw)
	for _, p := range a.peers {
		p.Trusted = false // re-verified on the next beacon
	}
	a.stopClientLocked()
	a.cfg.save()
	a.mu.Unlock()
	a.poke()
	return nil
}

func (a *Agent) SetName(name string) error {
	if name == "" || len(name) > 40 {
		return errors.New("tên không hợp lệ")
	}
	a.mu.Lock()
	a.cfg.Name = name
	a.cfg.save()
	a.mu.Unlock()
	a.poke()
	return nil
}

// clipboardOn is read by the server/client before every clipboard transfer,
// sometimes while they hold their own locks, so it must not take a.mu.
func (a *Agent) clipboardOn() bool { return a.shareClip.Load() }

func (a *Agent) SetShareClipboard(on bool) {
	a.shareClip.Store(on)
	a.mu.Lock()
	a.cfg.ShareClipboard = on
	a.cfg.save()
	a.mu.Unlock()
}

func (a *Agent) SetOptions(swap bool, speed float64) {
	a.mu.Lock()
	a.cfg.SwapCmdCtrl = swap
	if speed >= 0.25 && speed <= 5 {
		a.cfg.Speed = speed
		a.srv.SetSpeed(speed)
	}
	a.stopClientLocked() // reconnect with the new swap setting
	a.cfg.save()
	a.mu.Unlock()
	a.poke()
}

// SetHost makes device id the host for the whole group ("" = stop sharing).
func (a *Agent) SetHost(id string) error {
	a.mu.Lock()
	defer a.poke()
	defer a.mu.Unlock()
	if a.key == nil {
		return errors.New("hãy đặt mật khẩu nhóm trước")
	}
	if id != "" && id != a.cfg.ID {
		if p := a.peers[id]; p == nil || !p.Trusted {
			return errors.New("thiết bị này chưa cùng nhóm (khác mật khẩu?)")
		}
	}
	a.cfg.Shared.Host = id
	a.bumpLocked()
	return nil
}

func (a *Agent) SetLayout(l map[string]server.Cell) error {
	a.mu.Lock()
	defer a.poke()
	defer a.mu.Unlock()
	if a.key == nil {
		return errors.New("hãy đặt mật khẩu nhóm trước")
	}
	seen := map[server.Cell]string{}
	for id, c := range l {
		if other, dup := seen[c]; dup {
			return fmt.Errorf("hai thiết bị cùng một ô: %s, %s", other, id)
		}
		seen[c] = id
	}
	a.cfg.Shared.Layout = l
	a.bumpLocked()
	return nil
}

// RequestPermission asks macOS for Accessibility access and opens the
// matching System Settings page.
func (a *Agent) RequestPermission() bool {
	ok := capture.Trusted(true)
	if !ok && runtime.GOOS == "darwin" {
		exec.Command("open", "x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility").Start()
	}
	return ok
}

// Shutdown returns the cursor home and disconnects before the app exits.
func (a *Agent) Shutdown() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.srv.SetActive(false)
	if a.cli != nil {
		a.cli.Stop()
		a.cli = nil
	}
}

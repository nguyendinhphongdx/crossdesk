package netcheck

import (
	"errors"
	"net"
	"os/exec"
	"strings"
)

// Check inspects the path to peerIP. It runs commands, so do not call it
// while holding locks.
func Check(peerIP string) Result {
	out, _ := exec.Command("networksetup", "-listallhardwareports").Output()
	r := Result{WiFi: "no"}
	ifc := interfaceTo(peerIP)
	if ifc == "" {
		return Result{}
	}
	if ifc != wifiDevice(string(out)) {
		return r
	}
	r.WiFi = "yes"
	if exec.Command("pgrep", "-f", "Wi-Fi.appex/Contents/MacOS/Wi-Fi").Run() == nil {
		r.Causes = append(r.Causes, SettingsScan)
	}
	if i, err := net.InterfaceByName("awdl0"); err == nil && i.Flags&net.FlagUp != 0 {
		r.Causes = append(r.Causes, AWDL)
	}
	return r
}

// wifiDevice finds the Wi-Fi device (usually en0) in networksetup output.
func wifiDevice(out string) string {
	wifi := false
	for _, line := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(line, "Hardware Port: "); ok {
			wifi = p == "Wi-Fi" || p == "AirPort"
		} else if d, ok := strings.CutPrefix(line, "Device: "); ok && wifi {
			return strings.TrimSpace(d)
		}
	}
	return ""
}

// Fix runs an action the user picked in the app.
func Fix(action string) error {
	switch action {
	case "quit-settings":
		return exec.Command("pkill", "-TERM", "-x", "System Settings").Run()
	case "open-airdrop":
		return exec.Command("open", "x-apple.systempreferences:com.apple.AirDrop-Handoff-Settings.extension").Run()
	}
	return errors.New("unknown action")
}

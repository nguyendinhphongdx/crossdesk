// Package netcheck looks for things on this machine that make Wi-Fi stall.
package netcheck

import "net"

type Cause string

const (
	AWDL         Cause = "awdl"          // AirDrop / Handoff channel hopping
	SettingsScan Cause = "settings-scan" // System Settings' Wi-Fi page scanning
)

type Result struct {
	WiFi   string  `json:"wifi"` // "yes", "no", or "" when unknown
	Causes []Cause `json:"causes"`
}

// interfaceTo returns the interface that traffic to ip leaves through.
// Connecting a UDP socket only picks a route; nothing is sent.
func interfaceTo(ip string) string {
	c, err := net.Dial("udp", net.JoinHostPort(ip, "9"))
	if err != nil {
		return ""
	}
	defer c.Close()
	local := c.LocalAddr().(*net.UDPAddr).IP
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.Equal(local) {
				return ifc.Name
			}
		}
	}
	return ""
}

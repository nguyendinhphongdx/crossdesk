package agent

import (
	"net"
	"testing"

	"crossdesk/internal/client"
)

// With no live session there is nothing to warn about, even if a client
// object from an earlier connection is still around.
func TestNoNetIssueWithoutConnection(t *testing.T) {
	a := testAgent(t, "mac", "pw")
	a.initLinks(1)
	a.cfg.Shared.Host = "pc"
	a.peers["pc"] = &peer{Beacon: Beacon{ID: "pc", Name: "pc"}, IP: net.IPv4(10, 0, 0, 1)}
	a.cli = &client.Client{}
	if issue, _ := a.worstLocked(); issue != nil {
		t.Fatalf("unexpected issue %+v", issue)
	}
}

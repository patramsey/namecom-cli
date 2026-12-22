//go:build !windows

package dns

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/patramsey/namecom-cli/cmd/cmdutil"
)

// A real Ctrl-C ends the wait and not the process, which still says that the
// change was made.
func TestDNSCreate_WaitCtrlC(t *testing.T) {
	_, srv := newFakeZone(t)
	ns := checkDNS(t, "ns1.name.com")[0]
	waitFor(t, time.Minute)
	sent := false
	ns.OnReply(func(dnsmessage.Question, bool, *dnsmessage.Message) bool {
		if p, err := os.FindProcess(os.Getpid()); err == nil && !sent {
			sent = true
			_ = p.Signal(os.Interrupt)
		}
		return true
	})
	stdout, _, err := createWWW(t, srv, runOpts{}, "A", nil)
	if e, ok := errors.AsType[*cmdutil.WaitIncompleteError](err); !ok || !strings.Contains(e.Msg, "interrupted") || !strings.Contains(stdout, "Created") {
		t.Errorf("err = %v, stdout %q", err, stdout)
	}
}

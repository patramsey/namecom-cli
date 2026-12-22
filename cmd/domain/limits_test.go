package domain

import (
	"context"
	"testing"

	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/api"
	"github.com/patramsey/namecom-cli/internal/config"
	"github.com/patramsey/namecom-cli/internal/output"
)

// domain check does not offer a registration the profile's limits refuse, and
// the offer it does make goes through (#398). free.com is 12.99.
func TestCheck_OfferWithinLimits(t *testing.T) {
	for _, tc := range []struct {
		name    string
		limits  config.Limits
		offered bool
	}{
		{"none", config.Limits{}, true},
		{"at max_price", config.Limits{MaxPrice: 12.99}, true},
		{"above max_price", config.Limits{MaxPrice: 12}, false},
		{"read_only", config.Limits{ReadOnly: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer output.StubInteractive(true)()
			asked := false
			stubConfirm(t, func(bool, string) bool { asked = true; return true })
			var registered bool
			srv := checkRegisterServer(t, &registered)
			cmd := cmdForCheck(t, srv)
			client, err := api.New(api.Options{Creds: config.Credentials{Username: "u", Token: "t", Limits: tc.limits}, BaseURL: srv.URL, MaxRetries: -1})
			if err != nil {
				t.Fatal(err)
			}
			cmd.SetContext(context.WithValue(cmd.Context(), cmdutil.KeyClient, client))
			if err := runCheck(cmd, []string{"free.com"}); err != nil {
				t.Fatal(err)
			}
			if asked != tc.offered || registered != tc.offered {
				t.Errorf("offered %v and registered %v, want %v", asked, registered, tc.offered)
			}
		})
	}
}

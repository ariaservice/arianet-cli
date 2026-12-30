package commands

import (
	"strings"
	"testing"

	"github.com/ariaservice/arianet-cli/internal/api"
)

// stubRefusal fixes the arguments and the newer release a refusal's hints are made from.
func stubRefusal(args []string, newer string) func() {
	oldArgs, oldNewer := refusedArgs, refusedNewerFn
	refusedArgs = func() []string { return args }
	refusedNewerFn = func() string { return newer }
	return func() { refusedArgs, refusedNewerFn = oldArgs, oldNewer }
}

func TestARefusedCommandNamesItsScopesAndTheSameTokensAccess(t *testing.T) {
	defer stubRefusal([]string{"paas", "deploy"}, "")()
	_, hints := describeError(&api.APIError{Code: "forbidden", Status: 403, Message: "You do not have permission to do this."})
	all := strings.Join(hints, "\n")
	for _, want := range []string{"`arianet paas deploy` needs a token with:", "baas:apps:manage", "No new token is needed", TokenAccessURL, "whole service"} {
		if !strings.Contains(all, want) {
			t.Errorf("hints lack %q:\n%s", want, all)
		}
	}
	if strings.Contains(all, "upgrade") {
		t.Errorf("no upgrade hint without a newer release:\n%s", all)
	}
}

func TestARefusalOnAnOldVersionAsksToUpgradeFirst(t *testing.T) {
	defer stubRefusal([]string{"paas", "deploy"}, "v99.0.0")()
	_, hints := describeError(&api.APIError{Code: "insufficient_scope", Status: 403, Message: "This API token has no paas scope."})
	if len(hints) == 0 || !strings.Contains(hints[0], "arianet v99.0.0 is out") || !strings.Contains(hints[0], "arianet upgrade") {
		t.Errorf("first hint should ask to upgrade: %v", hints)
	}
}

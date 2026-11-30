package engine

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
)

func TestIdentityRefusalTellsTheUserInPersianWithThePanelLink(t *testing.T) {
	e := &Engine{}
	tool := &catalog.Tool{Name: "baas_createProject"}
	link := "https://panel.ariaservice.net/users/identify?return_to=%2Fbaas%2Fnew"
	body := json.RawMessage(`{"error":"Verify your identity","code":"identity_needed","reason":"identity_required","verify_url":"` + link + `"}`)
	res := e.APIErrorResult(tool, &APIError{Status: 403, Code: "identity_needed", Message: "Verify your identity", Reason: "identity_required", Body: body})
	text, _ := res.Content[0]["text"].(string)
	if !res.IsError || !strings.Contains(text, "احراز هویت") || !strings.Contains(text, link+" ؛") {
		t.Fatalf("identity refusal: %q", text)
	}
}

func TestIdentityHintNeverRelaysAForeignLink(t *testing.T) {
	for _, raw := range []string{"https://evil.example/x", "http://panel.ariaservice.net/users/identify", "https://ariaservice.net.evil.example/", "javascript:alert(1)", ""} {
		body, _ := json.Marshal(map[string]string{"verify_url": raw})
		if hint := identityHint(body); !strings.Contains(hint, DefaultIdentityURL+" ؛") {
			t.Errorf("%q: %q", raw, hint)
		}
	}
	if hint := identityHint(nil); !strings.Contains(hint, DefaultIdentityURL) {
		t.Errorf("no body: %q", hint)
	}
}

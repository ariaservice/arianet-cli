package commands

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ariaservice/arianet-cli/internal/update"
)

func releaseServer(t *testing.T, tag string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"` + tag + `","html_url":"https://example/releases/` + tag + `"}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestUnknownCommandAsksToUpgradeWhenNewerExists(t *testing.T) {
	t.Setenv(update.EnvDisable, "")
	srv := releaseServer(t, "v0.17.1")
	c := &update.Checker{CacheFile: filepath.Join(t.TempDir(), "update.json"), URL: srv.URL}
	hint := upgradeHintFor(errors.New(`unknown command "paas" for "arianet"`), "v0.15.0", c)
	if !strings.Contains(hint, `"paas" is not in your arianet 0.15.0`) || !strings.Contains(hint, "arianet upgrade") || !strings.Contains(hint, "0.17.1") {
		t.Fatalf("hint = %q", hint)
	}
}

func TestUnknownCommandOnLatestVersionKeepsCobraError(t *testing.T) {
	t.Setenv(update.EnvDisable, "")
	srv := releaseServer(t, "v0.17.1")
	c := &update.Checker{CacheFile: filepath.Join(t.TempDir(), "update.json"), URL: srv.URL}
	if hint := upgradeHintFor(errors.New(`unknown command "nope" for "arianet"`), "v0.17.1", c); hint != "" {
		t.Fatalf("hint on latest = %q", hint)
	}
}

func TestOtherErrorsAndDisabledNotifierGiveNoHint(t *testing.T) {
	srv := releaseServer(t, "v9.0.0")
	c := &update.Checker{CacheFile: filepath.Join(t.TempDir(), "update.json"), URL: srv.URL}
	if hint := upgradeHintFor(errors.New("no API token configured"), "v0.15.0", c); hint != "" {
		t.Fatalf("hint for other error = %q", hint)
	}
	t.Setenv(update.EnvDisable, "1")
	if hint := upgradeHintFor(errors.New(`unknown command "paas" for "arianet"`), "v0.15.0", c); hint != "" {
		t.Fatalf("hint with notifier disabled = %q", hint)
	}
}

func TestStaleCacheSaysLatestButAPIHasNewer(t *testing.T) {
	t.Setenv(update.EnvDisable, "")
	srv := releaseServer(t, "v0.17.1")
	cache := filepath.Join(t.TempDir(), "update.json")
	// A cache written yesterday says 0.15.0 is the latest; the API knows 0.17.1.
	c := &update.Checker{CacheFile: cache, URL: srv.URL}
	if _, err := (&update.Checker{CacheFile: cache, URL: releaseServer(t, "v0.15.0").URL}).Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hint := upgradeHintFor(errors.New(`unknown command "paas" for "arianet"`), "v0.15.0", c); !strings.Contains(hint, "0.17.1") {
		t.Fatalf("hint = %q", hint)
	}
}

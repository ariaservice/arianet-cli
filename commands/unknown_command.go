package commands

import (
	"context"
	"os"
	"regexp"
	"time"

	"github.com/ariaservice/arianet-cli/internal/config"
	"github.com/ariaservice/arianet-cli/internal/update"
)

// unknownCommandRe matches cobra's error for a command this build does not
// have: `unknown command "paas" for "arianet"`.
var unknownCommandRe = regexp.MustCompile(`^unknown command "([^"]+)" for "`)

// missingCommandLookup bounds the release lookup made for an unknown command.
const missingCommandLookup = 3 * time.Second

// upgradeHintFor returns, for an unknown-command error, the notice asking the
// user to upgrade when a newer release exists (owner rule: an old CLI must say
// "upgrade", never only "unknown command"). Empty otherwise.
func upgradeHintFor(err error, current string, checker *update.Checker) string {
	if err == nil {
		return ""
	}
	m := unknownCommandRe.FindStringSubmatch(err.Error())
	if m == nil || os.Getenv(update.EnvDisable) != "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), missingCommandLookup)
	defer cancel()
	rel := checker.NewerFor(ctx, current)
	if rel == nil {
		return ""
	}
	return update.MissingCommandNotice(current, rel.Version, m[1])
}

// defaultChecker is the release checker with the user's cache file.
func defaultChecker() *update.Checker {
	c := &update.Checker{}
	if dir, err := config.Dir(); err == nil {
		c.CacheFile = update.CacheFile(dir)
	}
	return c
}

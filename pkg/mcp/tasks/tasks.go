// Package tasks holds the task tools of the Arianet MCP servers: one tool
// for a whole job that takes several API calls (create a BaaS project and
// wait until it is ready, deploy a site, follow a deployment), asked for
// once and confirmed once. It is empty until the first task tools ship;
// a server adds them with engine.Options.Extra:
//
//	engine.New(cat, caller, engine.Options{Extra: tasks.Tools})
package tasks

import "github.com/ariaservice/arianet-cli/pkg/mcp/engine"

// Tools are the task tools served by e (none yet).
func Tools(e *engine.Engine) []*engine.Tool { return nil }

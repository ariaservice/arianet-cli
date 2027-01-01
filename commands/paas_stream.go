package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"time"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/printer"
)

// Following an app (arianet-infra-tasks#6092; owner rule 2026-12-31: no
// client follows progress by reading an endpoint again and again): deploy,
// `builds log --follow`, the wait for the services and `logs --follow`
// hold one server-sent event stream (GET /apps/{app}/stream, /logs/stream)
// and print what it pushes. A broken connection is resumed with
// Last-Event-ID. Reading again on a timer is left only for a server that
// has no stream (an older install), with a note under --verbose.

// paasStreamReconnects bounds the reconnects in a row of a stream that
// broke; paasStreamBackoff is the pause unit between them (tests shorten it).
var (
	paasStreamReconnects = 5
	paasStreamBackoff    = time.Second
)

// errDeadline is a follow that reached its deadline.
var errDeadline = errors.New("deadline")

// paasFollow reads a stream of the app (path under it, e.g. /stream) and
// hands each event to fn until fn says done or deadline. An error opening
// it the first time is returned (api.ErrNoStream: the server has none);
// later breaks are resumed from the last event's id.
func paasFollow(cc *api.CloudClient, path string, q url.Values, deadline time.Time, fn func(api.Event) (bool, error)) error {
	ctx := context.Background()
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	lastID, opened, fails := "", false, 0
	for {
		st, err := cc.Stream(ctx, path, q, lastID)
		if err != nil {
			if ctx.Err() != nil {
				return errDeadline
			}
			if !opened || api.IsNoStream(err) || !api.IsTransport(err) {
				return err
			}
			if fails++; fails > paasStreamReconnects {
				return err
			}
			verbosef("the event stream broke (%v); reconnecting", err)
			select {
			case <-ctx.Done():
				return errDeadline
			case <-time.After(time.Duration(fails) * paasStreamBackoff):
			}
			continue
		}
		if !opened {
			verbosef("following %s over one event stream", path)
		}
		opened, fails = true, 0
		for {
			ev, err := st.Next()
			if err != nil {
				_ = st.Close()
				if ctx.Err() != nil {
					return errDeadline
				}
				if !errors.Is(err, io.EOF) {
					verbosef("the event stream broke (%v); reconnecting", err)
				}
				break
			}
			if ev.ID != "" {
				lastID = ev.ID
			}
			done, err := fn(ev)
			if err != nil || done {
				_ = st.Close()
				return err
			}
		}
	}
}

// buildFinished is whether a build's state is final.
func buildFinished(status string) bool { return status != "queued" && status != "building" }

// streamBuild prints a build's output as it is written and returns its
// final state, over the app's stream.
func streamBuild(cc *api.CloudClient, app string, b paasBuild, deadline time.Time) (paasBuild, error) {
	var printed int64
	q := url.Values{"build": {strconv.FormatInt(b.ID, 10)}}
	err := paasFollow(cc, appPath(app)+"/stream", q, deadline, func(ev api.Event) (bool, error) {
		switch ev.Event {
		case "build.log":
			var l struct {
				Offset int64  `json:"offset"`
				Text   string `json:"text"`
			}
			if json.Unmarshal(ev.Data, &l) != nil {
				return false, nil
			}
			end := l.Offset + int64(len(l.Text))
			if end > printed && l.Offset <= printed {
				fmt.Print(printer.Clean(l.Text[printed-l.Offset:]))
				printed = end
			}
		case "build.status":
			var got paasBuild
			if json.Unmarshal(ev.Data, &got) == nil && buildFinished(got.Status) {
				b = got
				return true, nil
			}
		}
		return false, nil
	})
	if errors.Is(err, errDeadline) {
		return b, fmt.Errorf("build #%d is still %s; follow it with arianet paas builds log %d --follow", b.ID, b.Status, b.ID)
	}
	if err == nil && printed > 0 {
		fmt.Println()
	}
	return b, err
}

// streamRunning waits, over the app's stream, until no service is
// building or deploying; a failed service is an error with its reason.
func streamRunning(cc *api.CloudClient, app string, services []paasService, deadline time.Time) error {
	status := map[string]string{}
	for _, sv := range services {
		status[sv.Name] = sv.Status
	}
	shown := ""
	busy := func() string {
		for _, name := range sortedKeys(status) {
			switch status[name] {
			case "created", "queued", "building", "released", "deploying":
				return name + " is " + status[name]
			}
		}
		return ""
	}
	err := paasFollow(cc, appPath(app)+"/stream", nil, deadline, func(ev api.Event) (bool, error) {
		if ev.Event != "service.status" {
			return false, nil
		}
		var s struct {
			Service string  `json:"service"`
			Status  string  `json:"status"`
			Reason  *string `json:"reason"`
		}
		if json.Unmarshal(ev.Data, &s) != nil || s.Service == "" {
			return false, nil
		}
		status[s.Service] = s.Status
		if s.Status == "failed" {
			return true, serviceFailed(cc, app, s.Service, s.Reason)
		}
		b := busy()
		if b == "" {
			return true, nil
		}
		if b != shown {
			printer.Info("Starting: " + b + "...")
			shown = b
		}
		return false, nil
	})
	if errors.Is(err, errDeadline) {
		return errors.New(busy() + " after the wait; check arianet paas status")
	}
	return err
}

// serviceFailed is the error of a service that cannot run: the stream's
// reason, else its instances' (read once).
func serviceFailed(cc *api.CloudClient, app, service string, reason *string) error {
	msg := "service " + service + " cannot run"
	if reason != nil && *reason != "" {
		msg += ": " + *reason
	} else {
		var inst struct {
			Reason  *string `json:"reason"`
			Message *string `json:"message"`
		}
		_, _ = paasGet(cc, servicePath(app, service)+"/instances", nil, &inst)
		if inst.Reason != nil {
			msg += ": " + *inst.Reason
		}
		if inst.Message != nil {
			msg += " (" + *inst.Message + ")"
		}
	}
	return errors.New(msg + "; see arianet paas logs --service " + service)
}

// streamLogs prints the app's new log lines as they come (logs --follow).
func streamLogs(cc *api.CloudClient, app string, q url.Values, emit func([]paasLogLine)) error {
	return paasFollow(cc, appPath(app)+"/logs/stream", q, time.Time{}, func(ev api.Event) (bool, error) {
		if ev.Event != "log" {
			return false, nil
		}
		var l paasLogLine
		if json.Unmarshal(ev.Data, &l) == nil {
			emit([]paasLogLine{l})
		}
		if paasLogFollowDone != nil && paasLogFollowDone() {
			return true, nil
		}
		return false, nil
	})
}

// noStreamFallback says, under --verbose, that progress is read again
// because the server has no stream.
func noStreamFallback(what string, err error) {
	verbosef("no event stream for %s (%v): an older server; reading it again every few seconds instead", what, err)
}

// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dockwell/dockwell/internal/resource"
)

func TestSlowApplyStepsLogOnceWhileRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		e := &Engine{
			logger: slog.New(slog.NewTextHandler(&log, nil)),
			live:   map[string]*Progress{},
			now:    time.Now,
		}
		e.track("chg_slow", Progress{Steps: []StepProgress{
			{Ref: resource.Ref{Kind: "service", Name: "fast"}},
			{Ref: resource.Ref{Kind: "service", Name: "app"}, Action: resource.ActionReplace, Server: "srv_demo"},
		}})
		e.step("chg_slow", 0, StepRunning, "Starting fast")
		e.step("chg_slow", 0, StepDone, "Started fast")
		e.step("chg_slow", 1, StepRunning, "Starting app")
		time.Sleep(slowApplyStep - time.Second)
		synctest.Wait()
		if log.Len() != 0 {
			t.Fatalf("logged before the step was slow: %s", &log)
		}
		e.progressed("chg_slow", 1, resource.Activity{Phase: resource.PhasePulling, Message: "Pulling a layer"})
		time.Sleep(time.Second)
		synctest.Wait()
		for _, want := range []string{"level=INFO", "change=chg_slow", "step=2", "srv_demo", "STEP_PHASE_PULLING", "elapsed=30s"} {
			if !strings.Contains(log.String(), want) {
				t.Errorf("slow step log missed %q: %s", want, &log)
			}
		}
		e.step("chg_slow", 1, StepWaiting, "Waiting for the server")
		e.step("chg_slow", 1, StepRunning, "Starting app again")
		time.Sleep(slowApplyStep)
		e.step("chg_slow", 1, StepDone, "Started app")
		synctest.Wait()
		if got := strings.Count(log.String(), "\n"); got != 1 {
			t.Fatalf("logged %d lines, want one: %s", got, &log)
		}
	})
}

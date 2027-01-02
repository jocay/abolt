//go:build linux

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestParseCronAndMatches(t *testing.T) {
	for _, expr := range []string{
		"", "0 0 * *", "0 0 * * * *", "60 * * * *", "0 24 * * *", "0 0 0 * *", "0 0 32 * *",
		"0 0 * 0 *", "0 0 * 13 *", "0 0 * * 8", "-1 * * * *", "0-60 0 * * *", "0 20-3 * * *",
		"*/0 * * * *", "*/-2 * * * *", "1-5/0 * * * *", "*/* * * * *", "*/2/3 * * * *",
		"3/2 * * * *", "1- * * * *", ",1 * * * *", "1,,2 * * * *", "+1 * * * *", "0 0 * * mon",
	} {
		if _, err := parseCron(expr); err == nil {
			t.Errorf("accepted %q", expr)
		}
	}
	// 2024-01-07 is a Sunday.
	sunday := time.Date(2024, 1, 7, 9, 35, 12, 0, time.UTC)
	for _, tc := range []struct {
		expr    string
		matches bool
	}{
		{"* * * * *", true}, {"*/5 9 7 1 *", true}, {"*/10 * * * *", false},
		{"5,20-40/5 7-12/2 * 1,2 7", true}, {"5,20-40/5 8-12/2 * * 0", false},
		{"35 09 * * 0", true}, {"35 9 * * 6-7", true}, {"35 9 * * 1", false},
		{"35 9 8 * *", false}, {"35 9 7 * 1", true}, {"35 9 8 * 7", true},
		{"35 9 8 * 1", false}, {"35 9 7 2 7", false}, {"35 9 * 1 1-5", false},
	} {
		c, err := parseCron(tc.expr)
		if err != nil || c.matches(sunday) != tc.matches {
			t.Errorf("%q got %v, %v", tc.expr, c.matches(sunday), err)
		}
	}
}

func TestCronNext(t *testing.T) {
	zone := time.FixedZone("local", 5*3600+1800)
	for _, tc := range []struct{ expr, after, want string }{
		{"* * * * *", "2024-01-01 00:00:00", "2024-01-01 00:01:00"},
		{"*/15 * * * *", "2023-12-31 23:59:59", "2024-01-01 00:00:00"},
		{"0 9 * * 7", "2024-01-07 09:00:00", "2024-01-14 09:00:00"},
		{"0 0 29 2 *", "2024-02-28 12:00:00", "2024-02-29 00:00:00"},
		{"0 0 1 1 *", "2024-01-01 00:00:00", "2025-01-01 00:00:00"},
		{"0 0 29 2 *", "2024-03-01 00:00:00", ""},
		{"0 0 31 4 *", "2024-01-01 00:00:00", ""},
	} {
		const layout = "2006-01-02 15:04:05"
		after, err := time.ParseInLocation(layout, tc.after, zone)
		if err != nil {
			t.Fatal(err)
		}
		c, err := parseCron(tc.expr)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := c.next(after)
		if ok != (tc.want != "") || (ok && (got.Format(layout) != tc.want || got.Location() != zone || !c.matches(got))) {
			t.Errorf("%q after %v got %v, %t", tc.expr, after, got, ok)
		}
	}
}

func scheduledTestDef() scriptDef {
	return scriptDef{Name: "scheduled", Params: []scriptParam{{Name: "q", Required: true}},
		Steps:    []scriptStep{{Op: "open_url", URL: "https://example.org/{{q}}"}},
		Schedule: &scriptSchedule{Enabled: true, Cron: "* * * * *", Params: map[string]string{"q": "test"}}}
}

func TestScheduleValidationAndHTTP(t *testing.T) {
	def := scheduledTestDef()
	for _, schedule := range []scriptSchedule{
		{Enabled: true}, {Cron: "invalid"}, {Workspace: "unknown"}, {TimeoutSec: -1}, {TimeoutSec: 4}, {TimeoutSec: 61},
		{Enabled: true, Cron: "* * * * *"}, {Enabled: true, Cron: "* * * * *", Params: map[string]string{"q": "v", "other": "v"}},
	} {
		def.Schedule = &schedule
		if err := validateScript(def); err == nil {
			t.Errorf("accepted invalid schedule %+v", schedule)
		}
	}
	for _, schedule := range []scriptSchedule{{}, {TimeoutSec: 5, Workspace: "human"}, {TimeoutSec: 60, Workspace: "ai"}} {
		def.Schedule = &schedule
		if err := validateScript(def); err != nil {
			t.Fatal(err)
		}
	}
	def.Params[0].Default = "default"
	def.Schedule = &scriptSchedule{Enabled: true, Cron: "*/2 * * * *"}
	if err := validateScript(def); err != nil {
		t.Fatal(err)
	}

	store := testScriptStore(t, t.TempDir())
	def = scheduledTestDef()
	if _, err := store.save(def); err != nil {
		t.Fatal(err)
	}
	def.Name = "disabled"
	def.Schedule.Enabled = false
	def.Schedule.Params["q"] = "other"
	if _, err := store.save(def); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		s := &console{address: "127.0.0.1:8443", token: "paired", tokenExpiry: time.Now().Add(time.Hour), screens: &workspaces{}, scripts: store}
		var response struct {
			Scripts []scriptDef       `json:"scripts"`
			Next    map[string]string `json:"next_runs"`
		}
		body := scriptTestRequest(t, s.routes(), "/api/scripts", "", true, 200)
		want := time.Now().Truncate(time.Minute).Add(time.Minute).Format(time.RFC3339)
		if json.Unmarshal([]byte(body), &response) != nil || len(response.Scripts) != 2 || len(response.Next) != 1 ||
			response.Next["scheduled"] != want || response.Scripts[1].Schedule.Params["q"] != "test" {
			t.Fatal("unexpected next_runs", body)
		}
	})
}

type scheduleTestBridge struct {
	fakeScriptBridge
	asleep bool
}

func (b *scheduleTestBridge) call(ctx context.Context, args ...string) ([]byte, error) {
	if args[0] == "status" {
		b.calls = append(b.calls, args)
		return []byte(fmt.Sprintf(`{"workspace_id":%q,"interactive":%t,"workspace_access":true,"credential_storage_unlocked":true,"unattended":{"enabled":true}}`, args[1], !b.asleep)), nil
	}
	return b.fakeScriptBridge.call(ctx, args...)
}

func TestScheduleSkips(t *testing.T) {
	for state, wantReason := range map[string]string{
		"manual": "manual_control", "switching": "handover_in_progress", "help": "awaiting_human",
		"busy": "workspace_busy", "asleep": "can_act_reason=device_asleep",
	} {
		t.Run(state, func(t *testing.T) {
			s := &console{screens: &workspaces{}}
			a := &s.screens.ai
			b := &scheduleTestBridge{}
			def := scheduledTestDef()
			switch state {
			case "manual":
				a.manual = true
			case "switching":
				a.switching = true
			case "help":
				a.help = "pending"
			case "busy":
				a.ops.Lock()
			case "asleep":
				b.asleep = true
			}
			s.runScheduledScript(t.Context(), def, b)
			if state == "busy" {
				a.ops.Unlock()
			}
			history := s.scriptRuns().list()
			if len(history) != 1 || history[0].Actor != "schedule" || history[0].Status != "skipped" || history[0].Error != wantReason ||
				history[0].FinishedAt == "" || len(history[0].Logs) != 0 || a.cancel != nil || !a.ops.TryLock() {
				t.Fatal("bad skipped run", history)
			}
			a.ops.Unlock()
			if state == "asleep" {
				if len(b.calls) != 1 || !slices.Equal(b.calls[0], []string{"status", "ai"}) {
					t.Fatal("sleep check woke the device or lost the reason", history, b.calls)
				}
			} else if len(b.calls) != 0 || len(b.probes) != 0 {
				t.Fatal("busy screen touched", b.calls, b.probes)
			}
		})
	}
}

func TestScheduleManagedRun(t *testing.T) {
	for _, target := range []string{"", "human"} {
		def := scheduledTestDef()
		def.Schedule.Workspace = target
		s := &console{screens: &workspaces{}}
		b := &scheduleTestBridge{}
		ws := target
		if ws == "" {
			ws = "ai"
		}
		s.screen(ws).snapshot = "old"
		s.runScheduledScript(t.Context(), def, b)
		history := s.scriptRuns().list()
		want := [][]string{{"status", ws}, {"ai-open-url", ws, "https://example.org/test"}, {"status", ws}}
		if !slices.EqualFunc(b.calls, want, slices.Equal[[]string]) || len(history) != 1 || history[0].Status != "succeeded" || history[0].Actor != "schedule" ||
			history[0].WorkspaceID != ws || history[0].StepsCompleted != 1 || s.screen(ws).snapshot != "" || s.screen(ws).cancel != nil || !s.screen(ws).ops.TryLock() {
			t.Fatal("scheduled managed execution failed", b.calls, history)
		}
		s.screen(ws).ops.Unlock()
	}
}

func TestScheduleStopAndTakeover(t *testing.T) {
	for _, reason := range []string{"stop_id", "stop_workspace", "takeover", "timeout", "shutdown"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				s := &console{address: "127.0.0.1:8443", token: "paired", tokenExpiry: time.Now().Add(time.Hour), screens: &workspaces{}}
				def := scheduledTestDef()
				def.Steps = append([]scriptStep{{Op: "extract_text", SaveAs: "x"}, {Op: "sleep", MS: 60000}}, def.Steps...)
				b := &scheduleTestBridge{}
				b.meta = `{"windows":[{"nodes":[{"text":"first"}]}]}`
				a := &s.screens.ai
				go s.runScheduledScript(ctx, def, b)
				synctest.Wait()
				handler := s.routes()
				history := scriptTestRuns(t, handler)
				if len(history) != 1 || history[0].Status != "running" || history[0].CurrentStep != 2 || a.cancel == nil {
					t.Fatal(history)
				}
				start := time.Now()
				want, elapsed := "stopped", time.Duration(0)
				switch reason {
				case "takeover":
					s.mu.Lock()
					a.switching = true
					a.revision++
					a.invalidate()
					s.mu.Unlock()
				case "shutdown":
					cancel()
				case "timeout":
					want, elapsed = "failed", 45*time.Second
					time.Sleep(elapsed)
				default:
					body := `{"workspace":"ai"}`
					if reason == "stop_id" {
						body = fmt.Sprintf(`{"run_id":%q}`, history[0].RunID)
					}
					scriptTestRequest(t, handler, "/api/scripts/stop", body, true, 200, scriptTestOrigin)
				}
				synctest.Wait()
				rec := scriptTestRuns(t, handler)[0]
				if rec.Status != want || rec.Outputs["x"] != "first" || time.Since(start) != elapsed || len(b.calls) != 1 || a.cancel != nil || !a.ops.TryLock() {
					t.Fatal("scheduled script outlived stop or lost output", rec, b.calls)
				}
				a.ops.Unlock()
			})
		})
	}
}

func TestScheduleStartupAndMinuteDeduplication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		def := scheduledTestDef()
		s := &console{screens: &workspaces{ai: workspaceState{manual: true}}, scripts: &scriptStore{defs: map[string]scriptDef{def.Name: def}}}
		go s.runScheduler(ctx)
		synctest.Wait()
		for _, tc := range []struct {
			wait  time.Duration
			count int
		}{{4, 0}, {1, 1}, {53, 1}, {7, 2}} {
			time.Sleep(tc.wait * time.Second)
			synctest.Wait()
			if history := s.scriptRuns().list(); len(history) != tc.count {
				t.Fatal("wrong number of scheduled runs", history)
			}
		}
	})
}

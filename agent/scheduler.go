//go:build linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
)

type scriptSchedule struct {
	Enabled      bool              `json:"enabled"`
	Cron         string            `json:"cron"`
	Workspace    string            `json:"workspace,omitempty"`
	Params       map[string]string `json:"params,omitempty"`
	TimeoutSec   int               `json:"timeout_sec,omitempty"`
	WakeIfAsleep bool              `json:"wake_if_asleep,omitempty"`
}

func validateSchedule(def scriptDef) error {
	schedule := def.Schedule
	if schedule == nil {
		return nil
	}
	if schedule.Workspace != "" && !workspaceID(schedule.Workspace) {
		return errors.New("schedule workspace must be ai or human")
	}
	if schedule.TimeoutSec != 0 && (schedule.TimeoutSec < 5 || schedule.TimeoutSec > 60) {
		return errors.New("schedule timeout_sec must be 0 or 5..60")
	}
	if schedule.Enabled || schedule.Cron != "" {
		if _, err := parseCron(schedule.Cron); err != nil {
			return err
		}
	}
	if schedule.Enabled {
		if _, err := resolveScriptParams(def, schedule.Params); err != nil {
			return fmt.Errorf("schedule: %w", err)
		}
	}
	return nil
}

type cronField uint64

func (f cronField) has(value int) bool { return f&(1<<value) != 0 }

type cronExpr struct {
	minute, hour, dom, month, dow cronField
	eitherDay                     bool
}

func parseCron(expr string) (cronExpr, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return cronExpr{}, errors.New("cron requires minute hour day-of-month month day-of-week")
	}
	var c cronExpr
	for i, spec := range []struct {
		field    *cronField
		min, max int
	}{{&c.minute, 0, 59}, {&c.hour, 0, 23}, {&c.dom, 1, 31}, {&c.month, 1, 12}, {&c.dow, 0, 7}} {
		for _, part := range strings.Split(fields[i], ",") {
			base, stride, stepped := strings.Cut(part, "/")
			step := 1
			if stepped {
				n, err := strconv.ParseUint(stride, 10, 31)
				if err != nil || n == 0 {
					return cronExpr{}, fmt.Errorf("invalid cron step in field %d", i+1)
				}
				step = int(n)
			}
			lo, hi := spec.min, spec.max
			if base != "*" {
				left, right, ranged := strings.Cut(base, "-")
				if !ranged {
					if stepped {
						return cronExpr{}, fmt.Errorf("cron step requires * or a range in field %d", i+1)
					}
					right = left
				}
				a, errA := strconv.ParseUint(left, 10, 8)
				b, errB := strconv.ParseUint(right, 10, 8)
				lo, hi = int(a), int(b)
				if errA != nil || errB != nil || lo < spec.min || hi > spec.max || lo > hi {
					return cronExpr{}, fmt.Errorf("invalid cron range in field %d", i+1)
				}
			}
			for v := lo; v <= hi; v += step {
				*spec.field |= 1 << v
			}
		}
	}
	if c.dow.has(7) {
		c.dow |= 1
	}
	c.eitherDay = fields[2] != "*" && fields[4] != "*"
	return c, nil
}

func (c cronExpr) matchesDay(t time.Time) bool {
	if !c.month.has(int(t.Month())) {
		return false
	}
	dom, dow := c.dom.has(t.Day()), c.dow.has(int(t.Weekday()))
	if c.eitherDay {
		return dom || dow
	}
	return dom && dow
}

func (c cronExpr) matches(t time.Time) bool {
	return c.minute.has(t.Minute()) && c.hour.has(t.Hour()) && c.matchesDay(t)
}

func (c cronExpr) next(after time.Time) (time.Time, bool) {
	end := after.AddDate(0, 0, 366)
	for t := after.Truncate(time.Minute).Add(time.Minute); !t.After(end); {
		if !c.matchesDay(t) {
			// Skip whole nonmatching dates in local time, including DST changes.
			y, m, d := t.Date()
			nextDay := time.Date(y, m, d+1, 0, 0, 0, 0, t.Location())
			if nextDay.After(t) {
				t = nextDay
				continue
			}
		} else if c.hour.has(t.Hour()) && c.minute.has(t.Minute()) {
			return t, true
		}
		t = t.Add(time.Minute)
	}
	return time.Time{}, false
}

func nextScriptRuns(defs []scriptDef, now time.Time) map[string]string {
	next := make(map[string]string)
	for _, def := range defs {
		if def.Schedule == nil || !def.Schedule.Enabled {
			continue
		}
		if cron, err := parseCron(def.Schedule.Cron); err == nil {
			if t, ok := cron.next(now); ok {
				next[def.Name] = t.Format(time.RFC3339)
			}
		}
	}
	return next
}

func (s *console) runScheduler(ctx context.Context) {
	if s.scripts == nil {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(5 * time.Second):
	}
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	lastTriggered := make(map[string]time.Time)
	for ctx.Err() == nil {
		slot := time.Now().Truncate(time.Minute)
		for name, last := range lastTriggered {
			if last.Before(slot) {
				delete(lastTriggered, name)
			}
		}
		for _, def := range s.scripts.list() {
			if def.Schedule == nil || !def.Schedule.Enabled || lastTriggered[def.Name].Equal(slot) {
				continue
			}
			cron, err := parseCron(def.Schedule.Cron)
			if err == nil && cron.matches(slot) {
				lastTriggered[def.Name] = slot
				go s.runScheduledScript(ctx, def, s.bridge)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *console) runScheduledScript(parent context.Context, def scriptDef, b scriptBridge) {
	schedule := def.Schedule
	if parent.Err() != nil || schedule == nil || !schedule.Enabled {
		return
	}
	ws := schedule.Workspace
	if ws == "" {
		ws = "ai"
	}
	runs := s.scriptRuns()
	skip := func(reason string) {
		runs.recordSkipped("schedule", ws, def, reason)
		log.Printf("audit actor=schedule workspace=%s action=run_script script=%s status=skipped reason=%q", ws, def.Name, reason)
	}
	prepared, err := prepareSteps(def, schedule.Params)
	if err != nil {
		skip("invalid script or schedule parameters")
		return
	}
	timeout := schedule.TimeoutSec
	if timeout == 0 {
		timeout = 45
	}
	s.mu.Lock()
	a := s.screen(ws)
	var reason string
	switch {
	case a.switching:
		reason = "handover_in_progress"
	case a.manual:
		reason = "manual_control"
	case a.help != "":
		reason = "awaiting_human"
	case !a.ops.TryLock():
		reason = "workspace_busy"
	}
	if reason != "" {
		s.mu.Unlock()
		skip(reason)
		return
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(timeout)*time.Second)
	revision := a.revision
	a.cancel = cancel
	s.mu.Unlock()
	defer cancel()
	releaseLocked := func() {
		a.cancel = nil
		a.ops.Unlock()
	}
	guardLocked := func() error {
		if a.revision != revision || a.manual || a.switching || a.help != "" {
			return errHeld
		}
		return ctx.Err()
	}
	guard := func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		return guardLocked()
	}

	var status *workspaceStatusPayload
	if schedule.WakeIfAsleep {
		status, err = s.workspaceStatus(ctx, ws)
	} else {
		var data []byte
		data, err = b.call(ctx, "status", ws)
		status = &workspaceStatusPayload{}
		if err == nil {
			err = json.Unmarshal(data, status)
		}
	}
	s.mu.Lock()
	switch {
	case guardLocked() != nil:
		reason = "access_changed_or_cancelled"
	case err != nil || status == nil || status.ID != ws:
		reason = "workspace status unavailable"
	default:
		if ready := status.evaluate(s.owner(ws)); !ready.CanAct {
			reason = "can_act_reason=" + ready.Reason
		}
	}
	if reason != "" {
		releaseLocked()
		s.mu.Unlock()
		skip(reason)
		return
	}
	a.snapshot = ""
	rec := runs.start("schedule", ws, def, cancel)
	s.mu.Unlock()

	run, err := s.executeScript(ctx, rec, prepared, guard, b)
	s.mu.Lock()
	if interrupted := guardLocked(); interrupted != nil {
		err = interrupted
	}
	runs.complete(rec.RunID, run, err)
	releaseLocked()
	s.mu.Unlock()
	log.Printf("audit actor=schedule workspace=%s action=run_script script=%s ok=%t", ws, def.Name, err == nil && run.OK)
}

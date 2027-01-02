//go:build linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxScripts       = 32
	maxScriptBytes   = 256 << 10
	maxTopLevelSteps = 30
	maxBranchSteps   = 16
	maxBranchDepth   = 2
	maxStaticSteps   = 64
	maxExecutedSteps = 80
)

var (
	errScriptsUnavailable = errors.New("script store unavailable")
	errScriptNotFound     = errors.New("script not found")
	errScriptPersist      = errors.New("could not persist scripts")
	scriptNamePattern     = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,48}$`)
	paramNamePattern      = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,31}$`)
	placeholderPattern    = regexp.MustCompile(`\{\{([a-zA-Z][a-zA-Z0-9_]{0,31})\}\}`)
)

type scriptParam struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Default     string `json:"default,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

type scriptStep struct {
	Op           string       `json:"op"`
	Optional     bool         `json:"optional,omitempty"`
	Component    string       `json:"component,omitempty"`
	URL          string       `json:"url,omitempty"`
	URI          string       `json:"uri,omitempty"`
	Query        string       `json:"query,omitempty"`
	Text         string       `json:"text,omitempty"`
	ByTouch      *bool        `json:"by_touch,omitempty"`
	Index        int          `json:"index,omitempty"`
	TimeoutSec   int          `json:"timeout_sec,omitempty"`
	WaitMS       *int         `json:"wait_ms,omitempty"`
	X            int          `json:"x,omitempty"`
	Y            int          `json:"y,omitempty"`
	X1           int          `json:"x1,omitempty"`
	Y1           int          `json:"y1,omitempty"`
	X2           int          `json:"x2,omitempty"`
	Y2           int          `json:"y2,omitempty"`
	DurationMS   int          `json:"duration_ms,omitempty"`
	Key          string       `json:"key,omitempty"`
	MS           int          `json:"ms,omitempty"`
	PackageName  string       `json:"package_name,omitempty"`
	FileName     string       `json:"file_name,omitempty"`
	Retry        int          `json:"retry,omitempty"`
	RetryDelayMS int          `json:"retry_delay_ms,omitempty"`
	SaveAs       string       `json:"save_as,omitempty"`
	ThenSteps    []scriptStep `json:"then_steps,omitempty"`
	ElseSteps    []scriptStep `json:"else_steps,omitempty"`
}

type scriptDef struct {
	Name        string          `json:"name"`
	Title       string          `json:"title,omitempty"`
	Description string          `json:"description,omitempty"`
	Params      []scriptParam   `json:"params,omitempty"`
	Steps       []scriptStep    `json:"steps"`
	Schedule    *scriptSchedule `json:"schedule,omitempty"`
	UpdatedAt   string          `json:"updated_at,omitempty"`
}

func (def scriptDef) clone() scriptDef {
	def.Params = slices.Clone(def.Params)
	def.Steps = cloneSteps(def.Steps)
	if def.Schedule != nil {
		schedule := *def.Schedule
		schedule.Params = maps.Clone(schedule.Params)
		def.Schedule = &schedule
	}
	return def
}

func cloneSteps(steps []scriptStep) []scriptStep {
	steps = slices.Clone(steps)
	for i, step := range steps {
		if step.ByTouch != nil {
			v := *step.ByTouch
			steps[i].ByTouch = &v
		}
		if step.WaitMS != nil {
			v := *step.WaitMS
			steps[i].WaitMS = &v
		}
		steps[i].ThenSteps = cloneSteps(step.ThenSteps)
		steps[i].ElseSteps = cloneSteps(step.ElseSteps)
	}
	return steps
}

type scriptStore struct {
	mu   sync.RWMutex
	file *os.File
	defs map[string]scriptDef
}

func openScriptStore(dir string) (*scriptStore, error) {
	f, err := os.OpenFile(filepath.Join(dir, "scripts.json"), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	store := &scriptStore{file: f, defs: make(map[string]scriptDef)}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if info.Size() == 0 {
		return store, nil
	}
	// Never load a partially decoded table or replace a damaged file on startup.
	invalid := func() (*scriptStore, error) {
		log.Print("warning: invalid or oversized scripts.json, starting with an empty script store")
		return store, nil
	}
	if info.Size() > maxScriptBytes {
		return invalid()
	}
	data, err := io.ReadAll(io.LimitReader(f, maxScriptBytes))
	if err != nil {
		f.Close()
		return nil, err
	}
	var defs map[string]scriptDef
	if !utf8.Valid(data) || json.Unmarshal(data, &defs) != nil || defs == nil || len(defs) > maxScripts {
		return invalid()
	}
	for name, def := range defs {
		if name != def.Name || validateScript(def) != nil {
			return invalid()
		}
	}
	store.defs = defs
	return store, nil
}

func (store *scriptStore) close() { store.file.Close() }

func (store *scriptStore) list() []scriptDef {
	store.mu.RLock()
	defer store.mu.RUnlock()
	out := make([]scriptDef, 0, len(store.defs))
	for _, name := range slices.Sorted(maps.Keys(store.defs)) {
		out = append(out, store.defs[name].clone())
	}
	return out
}

func (store *scriptStore) get(name string) (scriptDef, bool) {
	store.mu.RLock()
	defer store.mu.RUnlock()
	def, ok := store.defs[name]
	return def.clone(), ok
}

// Publish the replacement table only after the existing file has been synced.
func (store *scriptStore) commit(defs map[string]scriptDef) error {
	data, err := json.Marshal(defs)
	if err != nil || len(data) > maxScriptBytes {
		return errors.New("script store exceeds 256 KiB")
	}
	if err := storeState(store.file, data); err != nil {
		return errScriptPersist
	}
	store.defs = defs
	return nil
}

func (store *scriptStore) save(def scriptDef) (scriptDef, error) {
	if err := validateScript(def); err != nil {
		return scriptDef{}, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if _, exists := store.defs[def.Name]; !exists && len(store.defs) >= maxScripts {
		return scriptDef{}, errors.New("at most 32 scripts are allowed")
	}
	def.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	next := maps.Clone(store.defs)
	next[def.Name] = def.clone()
	if err := store.commit(next); err != nil {
		return scriptDef{}, err
	}
	return def, nil
}

func (store *scriptStore) delete(name string) bool { return store.remove(name) == nil }

// API callers distinguish a missing script from a failed disk write.
func (store *scriptStore) remove(name string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if _, exists := store.defs[name]; !exists {
		return errScriptNotFound
	}
	next := maps.Clone(store.defs)
	delete(next, name)
	return store.commit(next)
}

func validScriptString(value string, limit int, clipboard bool) bool {
	return utf8.ValidString(value) && utf8.RuneCountInString(value) <= limit &&
		strings.IndexFunc(value, func(r rune) bool {
			return unicode.IsControl(r) && !(clipboard && (r == '\n' || r == '\t'))
		}) < 0
}

func (step *scriptStep) fields() []*string {
	return []*string{&step.Component, &step.URL, &step.URI, &step.Query, &step.Text, &step.Key, &step.PackageName, &step.FileName}
}

func walkSteps(steps []scriptStep, depth int, visit func(scriptStep, int) error) error {
	for i, step := range steps {
		if err := visit(step, depth); err != nil {
			return fmt.Errorf("step %d: %w", i+1, err)
		}
		if err := walkSteps(step.ThenSteps, depth+1, visit); err != nil {
			return fmt.Errorf("step %d then_steps: %w", i+1, err)
		}
		if err := walkSteps(step.ElseSteps, depth+1, visit); err != nil {
			return fmt.Errorf("step %d else_steps: %w", i+1, err)
		}
	}
	return nil
}

func validateScript(def scriptDef) error {
	if !scriptNamePattern.MatchString(def.Name) {
		return errors.New("invalid script name: use 1..48 letters, digits, underscores or hyphens")
	}
	if !validScriptString(def.Title, 64, false) || !validScriptString(def.Description, 240, false) {
		return errors.New("invalid script title or description")
	}
	if len(def.Params) > 8 || len(def.Steps) < 1 || len(def.Steps) > maxTopLevelSteps {
		return errors.New("scripts require 1..30 steps and at most 8 parameters")
	}
	declared := make(map[string]bool)
	for _, param := range def.Params {
		if !paramNamePattern.MatchString(param.Name) || declared[param.Name] ||
			!validScriptString(param.Default, 512, false) || !validScriptString(param.Description, 240, false) {
			return errors.New("invalid or duplicate script parameter")
		}
		declared[param.Name] = true
	}
	// Collect every declared output before checking references, including both
	// sides of a conditional. Only the chosen branch can assign it at runtime.
	total := 0
	if err := walkSteps(def.Steps, 0, func(step scriptStep, depth int) error {
		total++
		if total > maxStaticSteps {
			return errors.New("at most 64 steps including all branches")
		}
		if depth >= maxBranchDepth && step.Op == "if_text" {
			return errors.New("if_text nesting exceeds depth 2")
		}
		if err := validateScriptStep(step, true); err != nil {
			return err
		}
		if step.Op == "extract_text" {
			declared[step.SaveAs] = true
		}
		return nil
	}); err != nil {
		return err
	}
	if err := walkSteps(def.Steps, 0, func(step scriptStep, _ int) error {
		for _, field := range step.fields() {
			for _, match := range placeholderPattern.FindAllStringSubmatch(*field, -1) {
				if !declared[match[1]] {
					return fmt.Errorf("undeclared parameter %s", match[1])
				}
			}
			literal := placeholderPattern.ReplaceAllString(*field, "")
			if strings.Contains(literal, "{{") || strings.Contains(literal, "}}") {
				return errors.New("malformed parameter placeholder")
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return validateSchedule(def)
}

// Only the values of templated fields can be deferred. The op, allowed fields
// and numeric bounds are fixed at save time. Recheck every rendered value.
func validateScriptStep(step scriptStep, templates bool) error {
	dynamic := func(value string) bool { return templates && placeholderPattern.MatchString(value) }
	// A templated URL may supply the scheme itself. Otherwise validate the
	// literal scheme now, with placeholders standing in for individual parts.
	validLink := func(raw string, valid func(string) bool) bool {
		if !dynamic(raw) {
			return valid(raw)
		}
		if !validScriptString(raw, 2048, false) || strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
			return false
		}
		scheme, _, _ := strings.Cut(raw, ":")
		return dynamic(scheme) || valid(placeholderPattern.ReplaceAllString(raw, "1"))
	}
	if step.WaitMS != nil && (*step.WaitMS < 0 || *step.WaitMS > 3000) {
		return errors.New("wait_ms must be 0..3000")
	}
	if step.Index < 0 || step.Index >= 250 || step.TimeoutSec < 0 || step.TimeoutSec > 15 {
		return errors.New("index must be 0..249 and timeout_sec must be 1..15 when set")
	}
	if step.Retry < 0 || step.Retry > 5 || (step.RetryDelayMS != 0 && (step.RetryDelayMS < 200 || step.RetryDelayMS > 5000)) {
		return errors.New("retry must be 0..5 and retry_delay_ms must be 0 or 200..5000")
	}
	point := func(x, y int) bool { return x >= 0 && x < 2560 && y >= 0 && y < 2560 }
	// Clear the fields consumed by this op so stray arguments fail closed.
	extra := step
	extra.Op, extra.Optional = "", false
	extra.Retry, extra.RetryDelayMS = 0, 0
	switch step.Op {
	case "if_text":
		if step.Retry > 0 || step.TimeoutSec > 10 || strings.TrimSpace(step.Query) == "" || !validQuery(step.Query) {
			return errors.New("if_text requires a valid non-blank query, timeout_sec 0..10 and no retry")
		}
		if len(step.ThenSteps)+len(step.ElseSteps) == 0 || len(step.ThenSteps) > maxBranchSteps || len(step.ElseSteps) > maxBranchSteps {
			return errors.New("if_text requires at least one step and at most 16 per branch")
		}
		extra.Query, extra.TimeoutSec, extra.ThenSteps, extra.ElseSteps = "", 0, nil, nil
	case "extract_text":
		if !paramNamePattern.MatchString(step.SaveAs) || !validQuery(step.Query) || step.Index > 20 {
			return errors.New("extract_text requires a valid save_as, optional query and index 0..20")
		}
		extra.SaveAs, extra.Query, extra.Index = "", "", 0
	case "launch_app":
		pkg, activity, ok := strings.Cut(step.Component, "/")
		if (!dynamic(step.Component) && (!ok || pkg == "" || activity == "" || strings.Contains(activity, "/"))) || len(step.Component) > 512 ||
			strings.IndexFunc(step.Component, unicode.IsSpace) >= 0 || !validScriptString(step.Component, 512, false) {
			return errors.New("use an exact component from list_apps")
		}
		extra.Component = ""
	case "open_url":
		if !validLink(step.URL, validOpenURL) {
			return errors.New("invalid HTTP or HTTPS URL")
		}
		extra.URL = ""
	case "open_deeplink":
		if !validLink(step.URI, validDeepLink) {
			return errors.New("Invalid deep link URI")
		}
		extra.URI = ""
	case "wait_for_text", "click_text", "set_text":
		if strings.TrimSpace(step.Query) == "" || !validQuery(step.Query) {
			return errors.New("query must be non-blank and 1..128 characters without control characters")
		}
		extra.Query, extra.TimeoutSec = "", 0
		if step.Op != "wait_for_text" {
			extra.Index, extra.WaitMS = 0, nil
		}
		if step.Op == "click_text" {
			extra.ByTouch = nil
		}
		if step.Op == "set_text" {
			if step.Text == "" || !validText(step.Text) || !validScriptString(step.Text, 1000, false) {
				return errors.New("text required, up to 1000 UTF-16 units")
			}
			extra.Text = ""
		}
	case "tap":
		if !point(step.X, step.Y) {
			return errors.New("invalid tap coordinates")
		}
		extra.X, extra.Y, extra.WaitMS = 0, 0, nil
	case "swipe":
		if !point(step.X1, step.Y1) || !point(step.X2, step.Y2) || step.DurationMS < 1 || step.DurationMS > 700 {
			return errors.New("invalid swipe coordinates or duration")
		}
		extra.X1, extra.Y1, extra.X2, extra.Y2, extra.DurationMS, extra.WaitMS = 0, 0, 0, 0, 0, nil
	case "key":
		switch step.Key {
		case "back", "enter", "delete", "tab", "left", "right", "up", "down", "home":
		default:
			if !dynamic(step.Key) {
				return errors.New("unsupported navigation key")
			}
		}
		extra.Key, extra.WaitMS = "", nil
	case "sleep":
		if step.MS < 1 || step.MS > 60000 {
			return errors.New("sleep ms must be 1..60000")
		}
		extra.MS = 0
	case "force_stop":
		pkg := step.PackageName
		if dynamic(pkg) {
			pkg = placeholderPattern.ReplaceAllString(pkg, "example.app")
		}
		if !validPackageName(pkg) {
			return errors.New("Invalid package name")
		}
		extra.PackageName = ""
	case "install_apk":
		if !dynamic(step.FileName) && !validAPKFileName(step.FileName) ||
			strings.ContainsAny(step.FileName, "/\\") || strings.Contains(step.FileName, "..") ||
			!validScriptString(step.FileName, 180, false) {
			return errors.New("Invalid APK filename")
		}
		extra.FileName = ""
	case "set_clipboard":
		if step.Text == "" || !validClipboardText(step.Text) || !validScriptString(step.Text, 4000, true) {
			return errors.New("clipboard text required, up to 4000 UTF-16 units")
		}
		extra.Text = ""
	default:
		return errors.New("unknown script operation")
	}
	if !reflect.ValueOf(extra).IsZero() {
		return fmt.Errorf("unexpected field for %s", step.Op)
	}
	return nil
}

func renderTemplate(raw string, values map[string]string) (string, error) {
	var err error
	out := placeholderPattern.ReplaceAllStringFunc(raw, func(match string) string {
		name := match[2 : len(match)-2]
		value, ok := values[name]
		if !ok {
			err = fmt.Errorf("missing parameter or unassigned variable %s", name)
		}
		return value
	})
	if err != nil {
		return "", err
	}
	return out, nil
}

func resolveScriptParams(def scriptDef, supplied map[string]string) (map[string]string, error) {
	// Only parameters used exclusively as clipboard text may contain tabs or newlines.
	clipboard := make(map[string]bool)
	walkSteps(def.Steps, 0, func(step scriptStep, _ int) error {
		for _, field := range step.fields() {
			for _, match := range placeholderPattern.FindAllStringSubmatch(*field, -1) {
				name := match[1]
				allowed, seen := clipboard[name]
				clipboard[name] = (!seen || allowed) && step.Op == "set_clipboard" && field == &step.Text
			}
		}
		return nil
	})
	values := make(map[string]string, len(def.Params))
	for _, param := range def.Params {
		value, ok := supplied[param.Name]
		if !ok {
			value = param.Default
		}
		if param.Required && value == "" {
			return nil, fmt.Errorf("missing required parameter %s", param.Name)
		}
		if !validScriptString(value, 1000, clipboard[param.Name]) {
			return nil, fmt.Errorf("invalid value for parameter %s", param.Name)
		}
		values[param.Name] = value
	}
	for name := range supplied {
		if _, ok := values[name]; !ok {
			return nil, errors.New("undeclared script parameter")
		}
	}
	return values, nil
}

type preparedScript struct {
	steps []scriptStep
	vars  map[string]string
}

func renderStep(step scriptStep, vars map[string]string) (scriptStep, error) {
	for _, field := range step.fields() {
		value, err := renderTemplate(*field, vars)
		if err != nil {
			return scriptStep{}, err
		}
		*field = value
	}
	return step, validateScriptStep(step, false)
}

// Preflight parameter-only steps before any write, preserving the original
// templates for execution. An extraction may overwrite even a declared param.
func prepareSteps(def scriptDef, params map[string]string) (preparedScript, error) {
	if err := validateScript(def); err != nil {
		return preparedScript{}, err
	}
	values, err := resolveScriptParams(def, params)
	if err != nil {
		return preparedScript{}, err
	}
	outputs := make(map[string]bool)
	err = walkSteps(def.Steps, 0, func(step scriptStep, _ int) error {
		deferRender := false
		for _, field := range step.fields() {
			for _, match := range placeholderPattern.FindAllStringSubmatch(*field, -1) {
				if _, exists := values[match[1]]; !exists || outputs[match[1]] {
					deferRender = true
				}
			}
		}
		if step.Op == "extract_text" {
			outputs[step.SaveAs] = true
		}
		if deferRender {
			return nil
		}
		_, err := renderStep(step, values)
		return err
	})
	if err != nil {
		return preparedScript{}, err
	}
	return preparedScript{steps: def.Steps, vars: values}, nil
}

func scriptTimeout(seconds *int) (time.Duration, error) {
	if seconds == nil {
		return 45 * time.Second, nil
	}
	if *seconds < 5 || *seconds > 60 {
		return 0, errors.New("timeout_sec must be 5..60")
	}
	return time.Duration(*seconds) * time.Second, nil
}

type scriptRunResult struct {
	Script         string             `json:"script"`
	WorkspaceID    string             `json:"workspace_id"`
	OK             bool               `json:"ok"`
	StepsTotal     int                `json:"steps_total"`
	StepsCompleted int                `json:"steps_completed"`
	FailedStep     int                `json:"failed_step,omitempty"`
	Error          string             `json:"error,omitempty"`
	ElapsedMS      int64              `json:"elapsed_ms"`
	Results        []scriptStepResult `json:"results"`
	Outputs        map[string]string  `json:"outputs,omitempty"`
	TopActivity    *string            `json:"top_activity"`
	ObserveAgain   bool               `json:"observe_again"`
}

type scriptStepResult struct {
	Step      int            `json:"step"`
	Op        string         `json:"op"`
	OK        bool           `json:"ok"`
	Skipped   bool           `json:"skipped"`
	Optional  bool           `json:"optional"`
	Reason    string         `json:"reason"`
	ElapsedMS int64          `json:"elapsed_ms"`
	Detail    map[string]any `json:"detail"`
}

type scriptRunRecord struct {
	RunID          string             `json:"run_id"`
	Actor          string             `json:"actor"`
	Script         string             `json:"script"`
	Title          string             `json:"title,omitempty"`
	WorkspaceID    string             `json:"workspace_id"`
	Status         string             `json:"status"`
	CurrentStep    int                `json:"current_step,omitempty"`
	CurrentOp      string             `json:"current_op,omitempty"`
	StepsTotal     int                `json:"steps_total"`
	StepsCompleted int                `json:"steps_completed"`
	FailedStep     int                `json:"failed_step,omitempty"`
	Error          string             `json:"error,omitempty"`
	StartedAt      string             `json:"started_at"`
	FinishedAt     string             `json:"finished_at,omitempty"`
	ElapsedMS      int64              `json:"elapsed_ms"`
	TopActivity    *string            `json:"top_activity"`
	Logs           []scriptStepResult `json:"logs"`
	Outputs        map[string]string  `json:"outputs,omitempty"`
}

type trackedScriptRun struct {
	scriptRunRecord
	startedAt time.Time
}

type scriptRunControl struct {
	id, workspace, actor string
	stopRequested        bool
}

type scriptRunTracker struct {
	mu      sync.Mutex
	records []*trackedScriptRun
	// A long run can outlive its history slot while the other screen runs short scripts.
	active    []scriptRunControl
	stoppable map[string]context.CancelFunc
}

func (s *console) scriptRuns() *scriptRunTracker {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runs == nil {
		s.runs = &scriptRunTracker{}
	}
	return s.runs
}

func (t *scriptRunTracker) start(actor, ws string, def scriptDef, cancel context.CancelFunc) scriptRunRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec := t.addLocked(actor, ws, def, "running", "")
	t.active = slices.Insert(t.active, 0, scriptRunControl{id: rec.RunID, workspace: ws, actor: actor})
	if (actor == "web" || actor == "schedule") && cancel != nil {
		if t.stoppable == nil {
			t.stoppable = make(map[string]context.CancelFunc)
		}
		t.stoppable[rec.RunID] = cancel
	}
	return rec
}

func (t *scriptRunTracker) recordSkipped(actor, ws string, def scriptDef, reason string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.addLocked(actor, ws, def, "skipped", reason)
}

func (t *scriptRunTracker) addLocked(actor, ws string, def scriptDef, status, reason string) scriptRunRecord {
	id, _ := randomHex(8)
	now := time.Now().UTC()
	rec := scriptRunRecord{
		RunID: id, Actor: actor, Script: def.Name, Title: def.Title, WorkspaceID: ws,
		Status: status, Error: reason, StepsTotal: len(def.Steps), StartedAt: now.Format(time.RFC3339),
		Logs: []scriptStepResult{},
	}
	if status == "skipped" {
		rec.FinishedAt = rec.StartedAt
	}
	const limit = 12
	if len(t.records) == limit {
		t.records = t.records[:limit-1]
	}
	t.records = slices.Insert(t.records, 0, &trackedScriptRun{rec, now})
	return rec
}

func (t *scriptRunTracker) runningLocked(id string) *trackedScriptRun {
	for _, rec := range t.records {
		if rec.RunID == id && rec.Status == "running" {
			return rec
		}
	}
	return nil
}

func (t *scriptRunTracker) stepStart(runID string, step int, op string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if rec := t.runningLocked(runID); rec != nil {
		rec.CurrentStep, rec.CurrentOp = step, op
		rec.StepsTotal = max(rec.StepsTotal, step)
		rec.ElapsedMS = time.Since(rec.startedAt).Milliseconds()
	}
}

func (t *scriptRunTracker) stepDone(runID string, item scriptStepResult) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if rec := t.runningLocked(runID); rec != nil {
		rec.Logs = append(rec.Logs, item)
		if item.OK {
			rec.StepsCompleted++
		}
		rec.ElapsedMS = time.Since(rec.startedAt).Milliseconds()
	}
}

func (t *scriptRunTracker) finish(runID string, status string, res scriptRunResult, errMsg string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, active := range t.active {
		if active.id == runID {
			if active.stopRequested {
				status = "stopped"
			}
			t.active = slices.Delete(t.active, i, i+1)
			break
		}
	}
	delete(t.stoppable, runID)
	rec := t.runningLocked(runID)
	if rec == nil {
		return
	}
	now := time.Now().UTC()
	rec.CurrentStep, rec.CurrentOp = 0, ""
	rec.Status, rec.FinishedAt = status, now.Format(time.RFC3339)
	rec.ElapsedMS = now.Sub(rec.startedAt).Milliseconds()
	rec.TopActivity, rec.FailedStep, rec.Error = res.TopActivity, res.FailedStep, errMsg
	rec.Outputs = maps.Clone(res.Outputs)
	rec.StepsTotal = max(rec.StepsTotal, res.StepsTotal)
	if rec.Error == "" {
		rec.Error = res.Error
	}
	// Preserve steps that were already logged before cancellation.
	if len(res.Results) > len(rec.Logs) {
		rec.Logs = append(rec.Logs, res.Results[len(rec.Logs):]...)
	}
	rec.StepsCompleted = max(rec.StepsCompleted, res.StepsCompleted)
}

func (t *scriptRunTracker) complete(runID string, run scriptRunResult, err error) {
	status, message := "failed", run.Error
	if err != nil {
		message = err.Error()
		if errors.Is(err, context.Canceled) || errors.Is(err, errHeld) {
			status = "stopped"
		}
	} else if run.OK {
		status = "succeeded"
	}
	t.finish(runID, status, run, message)
}

func (t *scriptRunTracker) stopWeb(runID, ws string) (string, string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, active := range t.active {
		if (runID != "" && active.id != runID) || (runID == "" && active.workspace != ws) {
			continue
		}
		cancel := t.stoppable[active.id]
		if cancel == nil {
			return active.id, active.actor, false
		}
		if !active.stopRequested {
			t.active[i].stopRequested = true
			cancel()
		}
		return active.id, active.actor, true
	}
	return "", "", false
}

// Bridge details may contain nested JSON objects and arrays.
func cloneScriptDetail(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := maps.Clone(v)
		for key, item := range v {
			out[key] = cloneScriptDetail(item)
		}
		return out
	case []any:
		out := slices.Clone(v)
		for i, item := range v {
			out[i] = cloneScriptDetail(item)
		}
		return out
	default:
		return value
	}
}

func (t *scriptRunTracker) list() []scriptRunRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]scriptRunRecord, len(t.records))
	for i, run := range t.records {
		rec := run.scriptRunRecord
		if rec.Status == "running" {
			rec.ElapsedMS = time.Since(run.startedAt).Milliseconds()
		}
		if rec.TopActivity != nil {
			top := *rec.TopActivity
			rec.TopActivity = &top
		}
		rec.Logs = slices.Clone(rec.Logs)
		rec.Outputs = maps.Clone(rec.Outputs)
		for j, item := range rec.Logs {
			rec.Logs[j].Detail = cloneScriptDetail(item.Detail).(map[string]any)
		}
		out[i] = rec
	}
	return out
}

type scriptBridge interface {
	call(context.Context, ...string) ([]byte, error)
	observe(context.Context, string, string, bool, string, string, string) ([]byte, string, []byte, string, error)
}

type scriptRunner struct {
	bridge      scriptBridge
	waitStable  func(context.Context, string, time.Duration, *uint64) (string, *string, bool)
	onStepStart func(step int, op string)
	onStepDone  func(item scriptStepResult)
}

type manualScriptBridge struct{ bridge }

func (b manualScriptBridge) call(ctx context.Context, args ...string) ([]byte, error) {
	if len(args) > 0 {
		switch args[0] {
		case "ai-launch", "ai-open-url", "adb-deeplink", "ai-action":
			withManual := make([]string, len(args)+1)
			copy(withManual, args)
			withManual[len(args)] = "manual"
			return b.bridge.call(ctx, withManual...)
		}
	}
	return b.bridge.call(ctx, args...)
}

func (b manualScriptBridge) observe(ctx context.Context, ws, mode string, readOnly bool, filter, query, imageFormat string) ([]byte, string, []byte, string, error) {
	if !readOnly {
		return b.bridge.observeManual(ctx, ws, mode, filter, query, imageFormat)
	}
	return b.bridge.observe(ctx, ws, mode, true, filter, query, imageFormat)
}

func (s *console) executeScript(ctx context.Context, rec scriptRunRecord, steps preparedScript, checkGuard func() error, b scriptBridge) (scriptRunResult, error) {
	runs := s.scriptRuns()
	runner := scriptRunner{
		bridge: b, waitStable: s.waitStable,
		onStepStart: func(step int, op string) { runs.stepStart(rec.RunID, step, op) },
		onStepDone:  func(item scriptStepResult) { runs.stepDone(rec.RunID, item) },
	}
	return runner.executeSteps(ctx, rec.WorkspaceID, rec.Script, steps, checkGuard)
}

func (s *console) executeManualScript(ctx context.Context, rec scriptRunRecord, steps preparedScript, checkGuard func() error) (scriptRunResult, error) {
	return s.executeScript(ctx, rec, steps, checkGuard, manualScriptBridge{s.bridge})
}

func (r scriptRunner) executeScript(ctx context.Context, ws string, def scriptDef, params map[string]string, checkGuard func() error) (scriptRunResult, error) {
	if err := ctx.Err(); err != nil {
		return scriptRunResult{}, err
	}
	if err := checkGuard(); err != nil {
		return scriptRunResult{}, err
	}
	steps, err := prepareSteps(def, params)
	if err != nil {
		return scriptRunResult{}, err
	}
	return r.executeSteps(ctx, ws, def.Name, steps, checkGuard)
}

// Execute only the chosen branches. A retry consumes the same budget as a
// first attempt, but produces just one log entry for the logical step.
func (r scriptRunner) executeSteps(ctx context.Context, ws, name string, prepared preparedScript, checkGuard func() error) (scriptRunResult, error) {
	start := time.Now()
	guard := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return checkGuard()
	}
	steps, vars := prepared.steps, prepared.vars
	run := scriptRunResult{Script: name, WorkspaceID: ws, OK: true, StepsTotal: len(steps), ObserveAgain: true}
	executed := 0
	for len(steps) > 0 {
		if err := guard(); err != nil {
			run.OK = false
			return run, err
		}
		raw := steps[0]
		steps = steps[1:]
		number := len(run.Results) + 1
		if r.onStepStart != nil {
			r.onStepStart(number, raw.Op)
		}
		begin := time.Now()
		item := scriptStepResult{Step: number, Op: raw.Op, Optional: raw.Optional}
		step, err := renderStep(raw, vars)
		hard := false
		var branch []scriptStep
		switch {
		case executed >= maxExecutedSteps:
			item.Reason, hard = errStepLimit.Error(), true
		case err != nil:
			item.Reason, hard = err.Error(), true
		case step.Op == "if_text":
			executed++
			branch, item.Detail, err = r.chooseBranch(ctx, ws, step)
		default:
			var interrupted error
			item.Detail, err, interrupted = r.runWithRetry(ctx, ws, step, guard, &executed)
			if interrupted != nil {
				run.OK = false
				return run, interrupted
			}
			if err == nil && step.Op == "extract_text" {
				if run.Outputs == nil {
					run.Outputs = make(map[string]string)
				}
				value := item.Detail["value"].(string)
				run.Outputs[step.SaveAs], vars[step.SaveAs] = value, value
			}
		}
		// Cancellation may also surface as a socket error or a cancelled settle wait.
		if guardErr := guard(); guardErr != nil {
			run.OK = false
			return run, guardErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errHeld) {
			run.OK = false
			return run, err
		}
		if err != nil && item.Reason == "" {
			item.Reason, hard = scriptFailureReason(err), hardScriptError(err)
		}
		item.OK = item.Reason == ""
		item.ElapsedMS = time.Since(begin).Milliseconds()
		if item.OK {
			run.StepsCompleted++
			if len(branch) > 0 {
				run.StepsTotal += len(branch)
				steps = slices.Concat(branch, steps)
			}
		} else if item.Optional && !hard {
			item.Skipped = true
		} else {
			run.OK, run.FailedStep = false, number
			run.Error = fmt.Sprintf("step %d (%s): %s", number, raw.Op, item.Reason)
		}
		run.Results = append(run.Results, item)
		if r.onStepDone != nil {
			r.onStepDone(item)
		}
		if !run.OK {
			if hard {
				run.ElapsedMS = time.Since(start).Milliseconds()
				return run, nil
			}
			break
		}
	}
	if err := guard(); err != nil {
		run.OK = false
		return run, err
	}
	var status struct {
		Top *string `json:"visible_top_activity"`
	}
	if data, err := r.bridge.call(ctx, "status", ws); err == nil && json.Unmarshal(data, &status) == nil {
		run.TopActivity = status.Top
	}
	run.ElapsedMS = time.Since(start).Milliseconds()
	if err := guard(); err != nil {
		run.OK = false
		return run, err
	}
	return run, nil
}

func (r scriptRunner) chooseBranch(ctx context.Context, ws string, step scriptStep) ([]scriptStep, map[string]any, error) {
	_, _, err := r.findControl(ctx, ws, step)
	if err == nil {
		return step.ThenSteps, map[string]any{"matched": true, "branch": "then"}, nil
	}
	if !errors.Is(err, errNoMatch) {
		return nil, nil, err
	}
	choice := "else"
	if len(step.ElseSteps) == 0 {
		choice = "none"
	}
	return step.ElseSteps, map[string]any{"matched": false, "branch": choice}, nil
}

// A guard failure interrupts the entire run, even for optional actions.
func (r scriptRunner) runWithRetry(ctx context.Context, ws string, step scriptStep, guard func() error, executed *int) (detail map[string]any, stepErr, interrupted error) {
	delay := step.RetryDelayMS
	if delay == 0 {
		delay = 500
	}
	attempts := 0
	for {
		attempts++
		*executed++
		detail, stepErr = r.runStep(ctx, ws, step)
		if stepErr == nil || step.Op == "sleep" || attempts > step.Retry || hardScriptError(stepErr) {
			break
		}
		if *executed >= maxExecutedSteps {
			stepErr = errStepLimit
			break
		}
		if err := guard(); err != nil {
			return nil, nil, err
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(time.Duration(delay) * time.Millisecond):
		}
		if err := guard(); err != nil {
			return nil, nil, err
		}
	}
	if step.Op != "sleep" {
		if detail == nil {
			detail = make(map[string]any)
		}
		detail["attempts"] = attempts
	}
	return detail, stepErr, nil
}

func hardScriptError(err error) bool {
	if errors.Is(err, errStepLimit) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errHeld) {
		return true
	}
	var rejected bridgeRejection
	if errors.As(err, &rejected) {
		for _, reason := range []string{"device_asleep", "bfu_locked", "device_locked", "keyguard_locked", "display_busy", "wrong_user"} {
			if strings.Contains(rejected.Error(), reason) {
				return true
			}
		}
	}
	return false
}

var errNoMatch = errors.New("not_found")
var errStepLimit = fmt.Errorf("executed step limit exceeded (%d)", maxExecutedSteps)

func scriptFailureReason(err error) string {
	var rejected bridgeRejection
	var transport bridgeTransportError
	switch {
	case errors.Is(err, errStepLimit):
		return errStepLimit.Error()
	case errors.Is(err, errNoMatch):
		return "not_found"
	case errors.As(err, &transport):
		return "bridge_unreachable: result uncertain, observe before continuing"
	case errors.As(err, &rejected):
		msg := rejected.Error()
		if reason := deviceRejection(msg); reason != "" {
			return reason
		}
		for _, reason := range []string{"stale_snapshot", "display_busy", "unsupported_control", "off_screen_or_zero_area",
			"device_asleep", "display_inactive", "display_unavailable", "bfu_locked", "device_locked", "keyguard_locked", "wrong_user"} {
			if strings.Contains(msg, reason) {
				return reason
			}
		}
		return "bridge rejected action"
	}
	return "invalid bridge response"
}

func (r scriptRunner) runStep(ctx context.Context, ws string, step scriptStep) (map[string]any, error) {
	switch step.Op {
	case "extract_text":
		meta, _, _, _, err := r.bridge.observe(ctx, ws, "controls", true, "all", step.Query, "jpeg")
		if err != nil {
			return nil, err
		}
		var obs scriptObservation
		if json.Unmarshal(meta, &obs) != nil {
			return nil, errors.New("invalid observation from bridge")
		}
		for node := range obs.controls() {
			value := node.label()
			if value == "" || (node.InViewport != nil && !*node.InViewport) {
				continue
			}
			if step.Index > 0 {
				step.Index--
				continue
			}
			if utf8.RuneCountInString(value) > 1000 {
				value = string([]rune(value)[:1000])
			}
			return map[string]any{"save_as": step.SaveAs, "value": value}, nil
		}
		return nil, errNoMatch
	case "launch_app":
		return r.call(ctx, "ai-launch", ws, step.Component)
	case "open_url":
		return r.call(ctx, "ai-open-url", ws, step.URL)
	case "open_deeplink":
		return r.call(ctx, "adb-deeplink", ws, step.URI)
	case "force_stop":
		return r.call(ctx, "adb-force-stop", ws, step.PackageName)
	case "install_apk":
		return r.call(ctx, "adb-install-apk", step.FileName)
	case "set_clipboard":
		return r.call(ctx, "adb-clipboard", "set", step.Text)
	case "sleep":
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(step.MS) * time.Millisecond):
			return map[string]any{"ms": step.MS}, nil
		}
	case "wait_for_text", "click_text", "set_text":
		id, control, err := r.findControl(ctx, ws, step)
		if err != nil {
			return nil, err
		}
		if step.Op == "wait_for_text" {
			return map[string]any{"found": true}, nil
		}
		action, wait := "click", 800
		if step.Op == "set_text" {
			action, wait = "set_text", 600
		} else if step.ByTouch != nil {
			if *step.ByTouch {
				action = "click_touch"
			} else {
				action = "click_a11y"
			}
		}
		return r.act(ctx, ws, id, action, strconv.Itoa(control), step, wait)
	case "tap", "swipe", "key":
		_, id, _, _, err := r.bridge.observe(ctx, ws, "controls", false, "interactive", "", "jpeg")
		if err != nil {
			return nil, err
		}
		arg := step.Key
		switch step.Op {
		case "tap":
			arg = fmt.Sprintf("%d,%d", step.X, step.Y)
		case "swipe":
			arg = fmt.Sprintf("%d,%d,%d,%d,%d", step.X1, step.Y1, step.X2, step.Y2, step.DurationMS)
		}
		return r.act(ctx, ws, id, step.Op, arg, step, 1500)
	}
	return nil, errors.New("unknown script operation")
}

func (r scriptRunner) call(ctx context.Context, args ...string) (map[string]any, error) {
	data, err := r.bridge.call(ctx, args...)
	if err != nil {
		return nil, err
	}
	var detail map[string]any
	if json.Unmarshal(data, &detail) != nil || detail == nil {
		return nil, errors.New("invalid bridge response")
	}
	return detail, nil
}

func (r scriptRunner) act(ctx context.Context, ws, id, action, arg string, step scriptStep, wait int) (map[string]any, error) {
	if id == "" {
		return nil, bridgeRejection("stale_snapshot")
	}
	detail, err := r.call(ctx, "ai-action", ws, id, action, arg, step.Text)
	if err != nil {
		return nil, err
	}
	if step.WaitMS != nil {
		wait = *step.WaitMS
	}
	if wait > 0 {
		detail["settle"], _, _ = r.waitStable(ctx, ws, time.Duration(wait)*time.Millisecond, nil)
	}
	return detail, nil
}

type scriptControl struct {
	ID          int    `json:"control_id"`
	InViewport  *bool  `json:"in_viewport"`
	Clickable   bool   `json:"clickable"`
	Editable    bool   `json:"editable"`
	Password    bool   `json:"password"`
	Text        string `json:"text"`
	ContentDesc string `json:"content_desc"`
	Description string `json:"description"`
	Bounds      []int  `json:"bounds"`
}

func (node scriptControl) label() string {
	if !node.Password {
		for _, value := range []string{node.Text, node.ContentDesc, node.Description} {
			if strings.TrimSpace(value) != "" {
				return value
			}
		}
	}
	return ""
}

type scriptObservation struct {
	Count   int `json:"controls_count"`
	Windows []struct {
		Nodes    []scriptControl `json:"nodes"`
		Controls []scriptControl `json:"controls"`
	} `json:"windows"`
}

// The Android bridge names the controls "nodes" and content_desc "description".
func (obs *scriptObservation) controls() iter.Seq[scriptControl] {
	return func(yield func(scriptControl) bool) {
		for _, window := range obs.Windows {
			nodes := window.Controls
			if nodes == nil {
				nodes = window.Nodes
			}
			for _, node := range nodes {
				if !yield(node) {
					return
				}
			}
		}
	}
}

func (obs *scriptObservation) match(step scriptStep) (int, bool) {
	readOnly := step.Op == "wait_for_text" || step.Op == "if_text"
	if readOnly && obs.Count > 0 {
		return 0, true
	}
	var preferred, fallback []int
	for node := range obs.controls() {
		if readOnly {
			return 0, true
		}
		if node.ID <= 0 {
			continue
		}
		visible := node.InViewport != nil && *node.InViewport
		if step.Op == "click_text" && visible {
			if node.Clickable {
				preferred = append(preferred, node.ID)
			} else {
				fallback = append(fallback, node.ID)
			}
		}
		if step.Op == "set_text" && node.Editable {
			if visible {
				preferred = append(preferred, node.ID)
			} else {
				fallback = append(fallback, node.ID)
			}
		}
	}
	if len(preferred) == 0 {
		preferred = fallback
	}
	if step.Index >= len(preferred) {
		return 0, false
	}
	return preferred[step.Index], true
}

func (r scriptRunner) findControl(ctx context.Context, ws string, step scriptStep) (string, int, error) {
	seconds := step.TimeoutSec
	interval := 500 * time.Millisecond
	if step.Op == "if_text" {
		interval = 600 * time.Millisecond
	} else if seconds == 0 {
		seconds = 5
	}
	poll := ctx
	if seconds > 0 {
		var cancel context.CancelFunc
		poll, cancel = context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
		defer cancel()
	}
	deadline, timed := poll.Deadline()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for poll.Err() == nil && (!timed || time.Now().Before(deadline)) {
		meta, id, _, _, err := r.bridge.observe(poll, ws, "controls", step.Op == "wait_for_text" || step.Op == "if_text", "all", step.Query, "jpeg")
		if timed && !time.Now().Before(deadline) {
			break
		}
		if err != nil {
			return "", 0, err
		}
		var obs scriptObservation
		if json.Unmarshal(meta, &obs) != nil {
			return "", 0, errors.New("invalid observation from bridge")
		}
		if control, found := obs.match(step); found {
			return id, control, nil
		}
		if seconds == 0 {
			break
		}
		select {
		case <-poll.Done():
		case <-tick.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	return "", 0, errNoMatch
}

// Called with console.mu held. POSTs also pass the shared same-origin JSON check.
func (s *console) scriptGuard(w http.ResponseWriter, r *http.Request) bool {
	if !s.guard(w, r) {
		return false
	}
	if s.scripts == nil {
		writeError(w, 503, errScriptsUnavailable.Error())
		return false
	}
	return true
}

func (s *console) listScriptsHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.checkReadOrigin(w, r) {
		return
	}
	s.mu.Lock()
	allowed := s.scriptGuard(w, r)
	s.mu.Unlock()
	if !allowed {
		return
	}
	defs := s.scripts.list()
	next := nextScriptRuns(defs, time.Now())
	s.mu.Lock()
	allowed = s.guard(w, r)
	s.mu.Unlock()
	if allowed {
		// Preserve the original empty-store response for existing clients.
		result := map[string]any{"scripts": defs}
		if len(defs) > 0 {
			result["next_runs"] = next
		}
		writeJSON(w, 200, result)
	}
}

func (s *console) saveScriptHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Script *scriptDef `json:"script"`
	}
	if !readJSON(w, r, 64<<10, &req) {
		return
	}
	s.mu.Lock()
	allowed := s.scriptGuard(w, r)
	s.mu.Unlock()
	if !allowed {
		return
	}
	if req.Script == nil {
		writeError(w, 400, "Script is required")
		return
	}
	saved, err := s.scripts.save(*req.Script)
	if err != nil {
		status := 400
		if errors.Is(err, errScriptPersist) {
			status = 503
		}
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"saved": true, "script": saved})
}

func (s *console) listScriptRunsHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.checkReadOrigin(w, r) {
		return
	}
	s.mu.Lock()
	allowed := s.guard(w, r)
	s.mu.Unlock()
	if allowed {
		writeJSON(w, 200, map[string]any{"runs": s.scriptRuns().list()})
	}
}

func (s *console) stopScriptHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RunID     string `json:"run_id"`
		Workspace string `json:"workspace"`
	}
	if !readJSON(w, r, 512, &req) {
		return
	}
	runs := s.scriptRuns()
	s.mu.Lock()
	if !s.guard(w, r) {
		s.mu.Unlock()
		return
	}
	if req.RunID == "" && !workspaceID(req.Workspace) {
		s.mu.Unlock()
		writeError(w, 400, "Provide a run_id or workspace")
		return
	}
	id, actor, stopped := runs.stopWeb(req.RunID, req.Workspace)
	s.mu.Unlock()
	switch {
	case actor == "mcp":
		writeError(w, 409, "Take over this screen to stop an AI script")
	case stopped:
		writeJSON(w, 200, map[string]any{"stopped": true, "run_id": id})
	default:
		writeError(w, 404, "No running web or scheduled script found")
	}
}

func (s *console) deleteScriptHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if !readJSON(w, r, 512, &req) {
		return
	}
	s.mu.Lock()
	allowed := s.scriptGuard(w, r)
	s.mu.Unlock()
	if !allowed {
		return
	}
	if !scriptNamePattern.MatchString(req.Name) {
		writeError(w, 400, "Invalid script name")
		return
	}
	if err := s.scripts.remove(req.Name); err != nil {
		if errors.Is(err, errScriptNotFound) {
			writeError(w, 404, err.Error())
		} else {
			writeError(w, 503, err.Error())
		}
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": true, "name": req.Name})
}

func (s *console) runScriptHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Workspace  string            `json:"workspace"`
		Name       string            `json:"name"`
		Params     map[string]string `json:"params,omitempty"`
		TimeoutSec *int              `json:"timeout_sec,omitempty"`
		Async      bool              `json:"async,omitempty"`
	}
	if !readJSON(w, r, 16<<10, &req) {
		return
	}
	s.mu.Lock()
	if !s.scriptGuard(w, r) {
		s.mu.Unlock()
		return
	}
	a := s.screen(req.Workspace)
	timeout, err := scriptTimeout(req.TimeoutSec)
	if a == nil || !scriptNamePattern.MatchString(req.Name) || err != nil {
		s.mu.Unlock()
		writeError(w, 400, "Invalid workspace, script name or timeout_sec (5..60)")
		return
	}
	if !a.manual || a.switching {
		s.mu.Unlock()
		writeError(w, 409, "Take over this screen to run a script")
		return
	}
	if !a.ops.TryLock() {
		s.mu.Unlock()
		writeError(w, 409, "Workspace is busy")
		return
	}
	revision := a.revision
	s.mu.Unlock()

	// Fetch and validate the complete script before accepting a background run.
	def, ok := s.scripts.get(req.Name)
	if !ok {
		a.ops.Unlock()
		writeError(w, 404, errScriptNotFound.Error())
		return
	}
	steps, err := prepareSteps(def, req.Params)
	if err != nil {
		a.ops.Unlock()
		writeError(w, 400, err.Error())
		return
	}

	runs := s.scriptRuns()
	s.mu.Lock()
	if !s.guard(w, r) {
		s.mu.Unlock()
		a.ops.Unlock()
		return
	}
	if a.revision != revision || !a.manual || a.switching {
		s.mu.Unlock()
		a.ops.Unlock()
		writeError(w, 409, "Take over this screen to run a script")
		return
	}
	sessionToken := s.token
	deadline := time.Now().Add(timeout)
	if s.tokenExpiry.Before(deadline) {
		deadline = s.tokenExpiry
	}
	parent := s.ctx
	if !req.Async {
		parent = r.Context()
	} else if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithDeadline(parent, deadline)
	a.cancel = cancel
	if s.webScripts == nil {
		s.webScripts = make(map[*workspaceState]bool)
	}
	s.webScripts[a] = true
	a.snapshot = ""
	rec := runs.start("web", req.Workspace, def, cancel)
	s.mu.Unlock()

	// The background path must not retain the request or its context after HTTP 202.
	guard := func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.token != sessionToken || !time.Now().Before(s.tokenExpiry) || a.revision != revision || !a.manual || a.switching {
			return errHeld
		}
		return ctx.Err()
	}
	execute := func() (run scriptRunResult, err error) {
		defer func() {
			cancel()
			s.mu.Lock()
			delete(s.webScripts, a)
			a.cancel = nil
			a.ops.Unlock()
			runs.complete(rec.RunID, run, err)
			s.mu.Unlock()
			log.Printf("audit actor=web workspace=%s action=run_script ok=%t", req.Workspace, err == nil && run.OK)
		}()
		return s.executeManualScript(ctx, rec, steps, guard)
	}
	if req.Async {
		go execute()
		writeJSON(w, http.StatusAccepted, map[string]any{"accepted": true, "run_id": rec.RunID, "run": rec})
		return
	}
	run, err := execute()
	s.mu.Lock()
	allowed := s.guard(w, r)
	s.mu.Unlock()
	if !allowed {
		return
	}
	switch {
	case errors.Is(err, errHeld), errors.Is(err, context.Canceled):
		writeError(w, 409, "Script interrupted; check workspace ownership")
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, 408, "Script timed out")
	case err != nil:
		writeError(w, 400, err.Error())
	default:
		writeJSON(w, 200, run)
	}
}

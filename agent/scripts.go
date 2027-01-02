//go:build linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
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
	maxScripts     = 32
	maxScriptBytes = 256 << 10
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
	Op          string `json:"op"`
	Optional    bool   `json:"optional,omitempty"`
	Component   string `json:"component,omitempty"`
	URL         string `json:"url,omitempty"`
	URI         string `json:"uri,omitempty"`
	Query       string `json:"query,omitempty"`
	Text        string `json:"text,omitempty"`
	ByTouch     *bool  `json:"by_touch,omitempty"`
	Index       int    `json:"index,omitempty"`
	TimeoutSec  int    `json:"timeout_sec,omitempty"`
	WaitMS      *int   `json:"wait_ms,omitempty"`
	X           int    `json:"x,omitempty"`
	Y           int    `json:"y,omitempty"`
	X1          int    `json:"x1,omitempty"`
	Y1          int    `json:"y1,omitempty"`
	X2          int    `json:"x2,omitempty"`
	Y2          int    `json:"y2,omitempty"`
	DurationMS  int    `json:"duration_ms,omitempty"`
	Key         string `json:"key,omitempty"`
	MS          int    `json:"ms,omitempty"`
	PackageName string `json:"package_name,omitempty"`
	FileName    string `json:"file_name,omitempty"`
}

type scriptDef struct {
	Name        string        `json:"name"`
	Title       string        `json:"title,omitempty"`
	Description string        `json:"description,omitempty"`
	Params      []scriptParam `json:"params,omitempty"`
	Steps       []scriptStep  `json:"steps"`
	UpdatedAt   string        `json:"updated_at,omitempty"`
}

func (def scriptDef) clone() scriptDef {
	def.Params = slices.Clone(def.Params)
	def.Steps = slices.Clone(def.Steps)
	for i, step := range def.Steps {
		if step.ByTouch != nil {
			v := *step.ByTouch
			def.Steps[i].ByTouch = &v
		}
		if step.WaitMS != nil {
			v := *step.WaitMS
			def.Steps[i].WaitMS = &v
		}
	}
	return def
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

func validateScript(def scriptDef) error {
	if !scriptNamePattern.MatchString(def.Name) {
		return errors.New("invalid script name: use 1..48 letters, digits, underscores or hyphens")
	}
	if !validScriptString(def.Title, 64, false) || !validScriptString(def.Description, 240, false) {
		return errors.New("invalid script title or description")
	}
	if len(def.Params) > 8 || len(def.Steps) < 1 || len(def.Steps) > 30 {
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
	for i, step := range def.Steps {
		for _, field := range step.fields() {
			for _, match := range placeholderPattern.FindAllStringSubmatch(*field, -1) {
				if !declared[match[1]] {
					return fmt.Errorf("step %d: undeclared parameter %s", i+1, match[1])
				}
			}
			literal := placeholderPattern.ReplaceAllString(*field, "")
			if strings.Contains(literal, "{{") || strings.Contains(literal, "}}") {
				return fmt.Errorf("step %d: malformed parameter placeholder", i+1)
			}
		}
		if err := validateScriptStep(step, true); err != nil {
			return fmt.Errorf("step %d: %w", i+1, err)
		}
	}
	return nil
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
	point := func(x, y int) bool { return x >= 0 && x < 2560 && y >= 0 && y < 2560 }
	// Clear the fields consumed by this op so stray arguments fail closed.
	extra := step
	extra.Op, extra.Optional = "", false
	switch step.Op {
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
	if extra != (scriptStep{}) {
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
			err = fmt.Errorf("missing parameter %s", name)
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
	for _, step := range def.Steps {
		for _, field := range step.fields() {
			for _, match := range placeholderPattern.FindAllStringSubmatch(*field, -1) {
				name := match[1]
				allowed, seen := clipboard[name]
				clipboard[name] = (!seen || allowed) && step.Op == "set_clipboard" && field == &step.Text
			}
		}
	}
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

// Resolve the complete script before any device write. Parameter values are
// data, so a placeholder in a replacement is never interpreted a second time.
func prepareSteps(def scriptDef, params map[string]string) ([]scriptStep, error) {
	if err := validateScript(def); err != nil {
		return nil, err
	}
	values, err := resolveScriptParams(def, params)
	if err != nil {
		return nil, err
	}
	steps := slices.Clone(def.Steps)
	for i := range steps {
		for _, field := range steps[i].fields() {
			*field, err = renderTemplate(*field, values)
			if err != nil {
				return nil, err
			}
		}
		if err := validateScriptStep(steps[i], false); err != nil {
			return nil, fmt.Errorf("step %d: %w", i+1, err)
		}
	}
	return steps, nil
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
	activeWeb map[string]context.CancelFunc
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
	id, _ := randomHex(8)
	now := time.Now().UTC()
	rec := scriptRunRecord{
		RunID: id, Actor: actor, Script: def.Name, Title: def.Title, WorkspaceID: ws,
		Status: "running", StepsTotal: len(def.Steps), StartedAt: now.Format(time.RFC3339),
		Logs: []scriptStepResult{},
	}
	t.active = slices.Insert(t.active, 0, scriptRunControl{id: id, workspace: ws, actor: actor})
	if actor == "web" && cancel != nil {
		if t.activeWeb == nil {
			t.activeWeb = make(map[string]context.CancelFunc)
		}
		t.activeWeb[id] = cancel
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
	delete(t.activeWeb, runID)
	rec := t.runningLocked(runID)
	if rec == nil {
		return
	}
	now := time.Now().UTC()
	rec.CurrentStep, rec.CurrentOp = 0, ""
	rec.Status, rec.FinishedAt = status, now.Format(time.RFC3339)
	rec.ElapsedMS = now.Sub(rec.startedAt).Milliseconds()
	rec.TopActivity, rec.FailedStep, rec.Error = res.TopActivity, res.FailedStep, errMsg
	if rec.Error == "" {
		rec.Error = res.Error
	}
	// Cancellation may return an empty result after some steps were already logged.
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
		cancel := t.activeWeb[active.id]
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

func (s *console) executeScript(ctx context.Context, rec scriptRunRecord, steps []scriptStep, checkGuard func() error, b scriptBridge) (scriptRunResult, error) {
	runs := s.scriptRuns()
	runner := scriptRunner{
		bridge: b, waitStable: s.waitStable,
		onStepStart: func(step int, op string) { runs.stepStart(rec.RunID, step, op) },
		onStepDone:  func(item scriptStepResult) { runs.stepDone(rec.RunID, item) },
	}
	return runner.executeSteps(ctx, rec.WorkspaceID, rec.Script, steps, checkGuard)
}

func (s *console) executeManualScript(ctx context.Context, rec scriptRunRecord, steps []scriptStep, checkGuard func() error) (scriptRunResult, error) {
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

// Web and MCP preflight before publishing a run. Execute that exact set of steps.
func (r scriptRunner) executeSteps(ctx context.Context, ws, name string, steps []scriptStep, checkGuard func() error) (scriptRunResult, error) {
	start := time.Now()
	guard := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return checkGuard()
	}
	run := scriptRunResult{Script: name, WorkspaceID: ws, OK: true, StepsTotal: len(steps), ObserveAgain: true}
	for i, step := range steps {
		if err := guard(); err != nil {
			return scriptRunResult{}, err
		}
		if r.onStepStart != nil {
			r.onStepStart(i+1, step.Op)
		}
		begin := time.Now()
		detail, stepErr := r.runStep(ctx, ws, step)
		// Cancellation can surface as a socket error or a cancelled settle wait.
		// It must never be treated as an optional failure.
		if err := ctx.Err(); err != nil {
			return scriptRunResult{}, err
		}
		item := scriptStepResult{Step: i + 1, Op: step.Op, Optional: step.Optional, OK: stepErr == nil,
			ElapsedMS: time.Since(begin).Milliseconds(), Detail: detail}
		if stepErr == nil {
			run.StepsCompleted++
		} else {
			item.Reason = scriptFailureReason(stepErr)
			item.Skipped = step.Optional
			if !step.Optional {
				run.OK, run.FailedStep = false, i+1
				run.Error = fmt.Sprintf("step %d (%s): %s", i+1, step.Op, item.Reason)
			}
		}
		run.Results = append(run.Results, item)
		if r.onStepDone != nil {
			r.onStepDone(item)
		}
		if !run.OK {
			break
		}
	}
	if err := guard(); err != nil {
		return scriptRunResult{}, err
	}
	var status struct {
		Top *string `json:"visible_top_activity"`
	}
	if data, err := r.bridge.call(ctx, "status", ws); err == nil && json.Unmarshal(data, &status) == nil {
		run.TopActivity = status.Top
	}
	if err := guard(); err != nil {
		return scriptRunResult{}, err
	}
	run.ElapsedMS = time.Since(start).Milliseconds()
	return run, nil
}

var errNoMatch = errors.New("not_found")

func scriptFailureReason(err error) string {
	var rejected bridgeRejection
	var transport bridgeTransportError
	switch {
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

type scriptObservation struct {
	Count   int `json:"controls_count"`
	Windows []struct {
		Nodes []struct {
			ID         int  `json:"control_id"`
			InViewport bool `json:"in_viewport"`
			Clickable  bool `json:"clickable"`
			Editable   bool `json:"editable"`
		} `json:"nodes"`
	} `json:"windows"`
}

func (obs *scriptObservation) match(step scriptStep) (int, bool) {
	if step.Op == "wait_for_text" && obs.Count > 0 {
		return 0, true
	}
	var preferred, fallback []int
	for _, window := range obs.Windows {
		for _, node := range window.Nodes {
			if step.Op == "wait_for_text" {
				return 0, true
			}
			if node.ID <= 0 {
				continue
			}
			if step.Op == "click_text" && node.InViewport {
				if node.Clickable {
					preferred = append(preferred, node.ID)
				} else {
					fallback = append(fallback, node.ID)
				}
			}
			if step.Op == "set_text" && node.Editable {
				if node.InViewport {
					preferred = append(preferred, node.ID)
				} else {
					fallback = append(fallback, node.ID)
				}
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
	if seconds == 0 {
		seconds = 5
	}
	poll, cancel := context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
	defer cancel()
	deadline, _ := poll.Deadline()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for poll.Err() == nil && time.Now().Before(deadline) {
		meta, id, _, _, err := r.bridge.observe(poll, ws, "controls", step.Op == "wait_for_text", "all", step.Query, "jpeg")
		if !time.Now().Before(deadline) {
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
	s.mu.Lock()
	allowed = s.guard(w, r)
	s.mu.Unlock()
	if allowed {
		writeJSON(w, 200, map[string]any{"scripts": defs})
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
		writeError(w, 404, "No running web script found")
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

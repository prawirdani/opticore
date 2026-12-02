package acs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prawirdani/opticore/client"
	"github.com/prawirdani/opticore/internal/cwmp"
	"github.com/prawirdani/opticore/internal/hook"
	"github.com/prawirdani/opticore/internal/store"
)

// Sessions implements cwmp.Handler on top of the task queue.
type Sessions struct {
	Store       *store.Store
	Svc         *Service // used to create hook tasks through the same validator
	Logger      *log.Logger
	GPVBatch    int // exact names per GetParameterValues
	MaxAttempts int
	// CRMatchSource refuses a ConnectionRequestURL whose host is not the
	// Inform's source IP, so a spoofed Inform cannot redirect wakes or receive
	// connection-request credentials.
	CRMatchSource bool
	// AutoTreeRead queues one root get when the cache never held the whole
	// tree, so every device fills its tree without an operator task.
	AutoTreeRead bool

	Hook         *hook.Client // nil: no hook
	HookEvents   []string
	HookPrefetch []string
	HookTimeout  time.Duration
}

// state is the per-session data kept in cwmp.Session.Data.
type state struct {
	dev      store.Device
	root     string // "InternetGatewayDevice." or "Device."
	queue    []store.Task
	got      int // parameters counted across the chunks of one get
	reloaded bool

	crWanted bool
	crUser   string
	crPass   string

	events       []string
	informParams map[string]hook.Param

	// diag is the device's waiting diagnostic (ping, download_test or
	// upload_test); diagReady is set when this Inform carries
	// 8 DIAGNOSTICS COMPLETE.
	diag      *store.Task
	diagReady bool

	// hook drives the operator provisioner inside this session (§7).
	hook     *hookState
	apiQueue []store.Task // tasks that were queued before the hook

	treeQueued bool // the automatic tree read was queued in this session

	stop     bool // end this session (retryable fault: retry on the next wake)
	cur      *store.Task
	steps    []cwmp.Request // remaining RPCs of cur
	prev     map[string][2]string
	instance map[string]int // batch id -> last add_object instance
	dead     map[string]bool
}

type tag struct {
	kind string // "cr", "task", "hook"
	step string // "prev", "get", "set", "obj", "reboot", "reset", "prefetch"
}

// hookState is the step loop with the operator provisioner.
type hookState struct {
	started    time.Time
	step       int
	state      string
	prefetch   []string
	prefetched bool
	values     map[string]hook.Param // prefetched values
	running    bool                  // a hook batch is being executed
	done       bool                  // the provisioner said stop, or it failed
	ids        map[int64]bool        // task rows created by the hook
	results    []hook.Result
}

func (h *Sessions) st(s *cwmp.Session) *state { return s.Data.(*state) }

// crHostIs reports whether the URL's host is the IP addr.
func crHostIs(raw, addr string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	a, err1 := netip.ParseAddr(u.Hostname())
	b, err2 := netip.ParseAddr(addr)
	return err1 == nil && err2 == nil && a.Unmap() == b.Unmap()
}

func (h *Sessions) Inform(ctx context.Context, s *cwmp.Session, in *cwmp.Inform) error {
	rec := store.InformRecord{
		ID:           s.DeviceID,
		Serial:       in.DeviceID.SerialNumber,
		OUI:          in.DeviceID.OUI,
		ProductClass: in.DeviceID.ProductClass,
		LastAddr:     s.RemoteAddr,
		At:           time.Now().UTC(),
		Params:       make(map[string]store.Param, len(in.Params)),
	}
	if t, err := time.Parse(time.RFC3339, in.CurrentTime); err == nil {
		rec.CurrentTime = t
	}
	root := ""
	now := time.Now().UTC()
	for _, p := range in.Params {
		rec.Params[p.Name] = store.Param{Value: p.Value, Type: p.Type, UpdatedAt: &now}
		switch {
		case strings.HasSuffix(p.Name, ".ManagementServer.ConnectionRequestURL"):
			rec.CRURL = p.Value
			root = p.Name[:strings.Index(p.Name, ".")+1]
		case strings.HasSuffix(p.Name, ".DeviceInfo.SoftwareVersion"):
			rec.SoftwareVersion = p.Value
		case strings.HasSuffix(p.Name, ".ManagementServer.PeriodicInformInterval"):
			rec.InformInterval, _ = strconv.Atoi(p.Value)
		}
		if root == "" {
			if i := strings.Index(p.Name, "."); i > 0 {
				root = p.Name[:i+1]
			}
		}
	}
	crTrusted := true
	if rec.CRURL != "" && h.CRMatchSource && !crHostIs(rec.CRURL, s.RemoteAddr) {
		h.Logger.Printf("WARN inform: ConnectionRequestURL host is not the source address; ignoring it device=%s cr_url=%q remote=%s",
			s.DeviceID, rec.CRURL, s.RemoteAddr)
		for name := range rec.Params {
			if strings.HasSuffix(name, ".ManagementServer.ConnectionRequestURL") {
				delete(rec.Params, name)
			}
		}
		rec.CRURL = ""
		crTrusted = false // no credentials for an unverified sender
	}
	bootstrap := false
	for _, e := range in.Events {
		rec.Events = append(rec.Events, e.Code)
		if strings.HasPrefix(e.Code, "0 ") {
			bootstrap = true
		}
	}
	rec.Bootstrap = bootstrap
	dev, tasks, err := h.Store.RecordInform(ctx, rec)
	if err != nil {
		return err
	}
	diagComplete := false
	for _, code := range rec.Events {
		if strings.HasPrefix(code, "8 ") {
			diagComplete = true
		}
	}
	waiting, err := h.Store.WaitingDiagnostic(ctx, dev.ID)
	if err != nil {
		return err
	}
	st := &state{
		dev:       dev,
		root:      root,
		queue:     tasks,
		crWanted:  crTrusted && root != "" && (bootstrap || dev.CRSetAt == nil || dev.CRPassword == ""),
		instance:  map[string]int{},
		dead:      map[string]bool{},
		events:    rec.Events,
		diag:      waiting,
		diagReady: diagComplete,
	}
	if h.Hook != nil && client.Matches(rec.Events, h.HookEvents) {
		st.apiQueue, st.queue = tasks, nil
		st.hook = &hookState{
			started:  time.Now(),
			prefetch: h.HookPrefetch,
			values:   map[string]hook.Param{},
			ids:      map[int64]bool{},
		}
		st.informParams = make(map[string]hook.Param, len(in.Params))
		for _, p := range in.Params {
			st.informParams[p.Name] = hook.Param{Value: p.Value, Type: p.Type}
		}
	}
	s.Data = st
	h.Logger.Printf("inform device=%s events=%v retry=%d pending_tasks=%d version=%s",
		s.DeviceID, rec.Events, in.RetryCount, len(tasks), s.Version)
	return nil
}

func (h *Sessions) TransferComplete(ctx context.Context, s *cwmp.Session, tc *cwmp.TransferComplete) error {
	h.Logger.Printf("transfer complete device=%s command_key=%q fault_code=%d",
		s.DeviceID, tc.CommandKey, tc.FaultCode)
	return nil
}

func (h *Sessions) Next(ctx context.Context, s *cwmp.Session) (cwmp.Request, bool, error) {
	st := h.st(s)
	if st.stop {
		return cwmp.Request{}, false, nil
	}
	if st.crWanted {
		st.crWanted = false
		st.crUser, st.crPass = randHex(6), randHex(12)
		ms := st.root + "ManagementServer."
		return cwmp.Request{
			Kind: cwmp.ReqSetParameterValues,
			Values: []cwmp.ParamValue{
				{Name: ms + "ConnectionRequestUsername", Value: st.crUser, Type: "xsd:string"},
				{Name: ms + "ConnectionRequestPassword", Value: st.crPass, Type: "xsd:string"},
			},
			Key: "opticore-cr",
			Tag: tag{kind: "cr"},
		}, true, nil
	}
	// 8 DIAGNOSTICS COMPLETE reads the waiting diagnostic before anything else.
	if st.diag != nil && st.diagReady {
		st.diagReady = false
		if names, err := diagRead(st.root, st.diag.Name); err != nil {
			waiting := st.diag
			st.diag = nil
			if err := h.fail(ctx, s, waiting, 0, err.Error()); err != nil {
				return cwmp.Request{}, false, err
			}
		} else {
			st.cur = st.diag
			st.steps = nil
			return cwmp.Request{
				Kind:  cwmp.ReqGetParameterValues,
				Names: names,
				Tag:   tag{"task", "diagget"},
			}, true, nil
		}
	}
	for {
		// The provisioner runs before the queued API tasks (§7).
		if st.hook != nil && !st.hook.done && !st.hook.running && len(st.steps) == 0 {
			req, ok, err := h.hookNext(ctx, s, st)
			if err != nil {
				return cwmp.Request{}, false, err
			}
			if ok {
				return req, true, nil
			}
		}
		if len(st.steps) > 0 {
			req := st.steps[0]
			st.steps = st.steps[1:]
			return req, true, nil
		}
		if len(st.queue) == 0 {
			if st.hook != nil && st.hook.running {
				st.hook.running = false // hook batch drained; ask the provisioner again
				continue
			}
			if st.hook != nil && !st.hook.done {
				continue // hookNext runs on the next iteration
			}
			if st.reloaded {
				// Last in the session: the whole-tree read never delays the
				// credentials, the hook or queued work.
				queued, err := h.autoTreeRead(ctx, s, st)
				if err != nil {
					return cwmp.Request{}, false, err
				}
				if !queued {
					return cwmp.Request{}, false, nil
				}
				continue
			}
			st.reloaded = true // pick up tasks enqueued during this session, once
			tasks, err := h.Store.PendingTasks(ctx, s.DeviceID)
			if err != nil {
				return cwmp.Request{}, false, err
			}
			st.queue = append(st.apiQueue, tasks...)
			st.apiQueue = nil
			continue
		}
		t := st.queue[0]
		st.queue = st.queue[1:]
		if isDiag(t.Name) && st.diag != nil {
			continue // one diagnostic per device waits at a time
		}
		if isDiag(t.Name) {
			st.diagReady = false // this Inform's 8 event is for an older diagnostic
		}
		if t.BatchID != nil && st.dead[*t.BatchID] {
			continue
		}
		if err := h.Store.StartTask(ctx, t.ID); errors.Is(err, store.ErrTaskNotPending) {
			continue // cancelled or taken meanwhile
		} else if err != nil {
			return cwmp.Request{}, false, err
		}
		t.Attempts++
		steps, err := h.plan(st, &t)
		if err != nil {
			if err := h.fail(ctx, s, &t, 0, err.Error()); err != nil {
				return cwmp.Request{}, false, err
			}
			continue
		}
		st.cur, st.steps, st.prev, st.got = &t, steps, nil, 0
	}
}

// autoTreeRead queues one ordinary get of the whole tree when the device has
// never had its tree read. It runs through the task queue like an operator
// task, so it shows in the task log and is validated the same way. ok is true
// when a task was queued for this session.
func (h *Sessions) autoTreeRead(ctx context.Context, s *cwmp.Session, st *state) (bool, error) {
	if !h.AutoTreeRead || st.treeQueued || st.root == "" || st.dev.TreeReadAt != nil || h.Svc == nil {
		return false, nil
	}
	st.treeQueued = true
	busy, err := h.Store.HasPendingRootGet(ctx, s.DeviceID, st.root)
	if err != nil {
		return false, err
	}
	if busy {
		return false, nil // an operator get will fill the cache
	}
	created, err := h.Svc.CreateTasks(ctx, s.DeviceID, []store.NewTask{{Name: "get"}})
	if err != nil {
		h.Logger.Printf("WARN auto tree read rejected device=%s err=%v", s.DeviceID, err)
		return false, nil
	}
	if len(created) == 0 {
		return false, nil
	}
	h.Logger.Printf("auto tree read queued device=%s task=%d", s.DeviceID, created[0].ID)
	st.queue = append(st.queue, created[0])
	return true, nil
}

// maxHookSteps bounds the step loop so a provisioner cannot keep a session
// open forever, on top of HookTimeout.
const maxHookSteps = 8

// hookNext performs the prefetch, then one provisioner step, and queues the
// tasks it returns. ok is false when there is nothing to send, in which case
// the caller continues with the queue.
func (h *Sessions) hookNext(ctx context.Context, s *cwmp.Session, st *state) (cwmp.Request, bool, error) {
	hk := st.hook
	if h.HookTimeout > 0 && time.Since(hk.started) > h.HookTimeout {
		h.endHook(s, hk, "hook timeout")
		return cwmp.Request{}, false, nil
	}
	if len(hk.prefetch) > 0 && !hk.prefetched {
		hk.prefetched = true
		return cwmp.Request{
			Kind:  cwmp.ReqGetParameterValues,
			Names: hk.prefetch,
			Tag:   tag{kind: "hook", step: "prefetch"},
		}, true, nil
	}
	if hk.step >= maxHookSteps {
		h.endHook(s, hk, "step limit reached")
		return cwmp.Request{}, false, nil
	}
	hk.step++
	reply, err := h.Hook.Step(ctx, hook.Step{
		Step: hk.step,
		Device: hook.Device{
			ID: s.DeviceID, Serial: st.dev.Serial, OUI: st.dev.OUI,
			ProductClass: st.dev.ProductClass, SoftwareVersion: st.dev.SoftwareVersion,
		},
		Events:   st.events,
		Params:   st.informParams,
		Prefetch: hk.values,
		Results:  hk.results,
		State:    hk.state,
	})
	if err != nil {
		// The hook failed: the session continues and SSE still publishes the
		// Inform, so an external client can react (§7).
		h.Logger.Printf("WARN hook failed; continuing without it device=%s step=%d err=%v", s.DeviceID, hk.step, err)
		h.endHook(s, hk, "hook call failed")
		return cwmp.Request{}, false, nil
	}
	hk.results = nil
	hk.state = reply.State
	if len(reply.Tasks) == 0 {
		h.endHook(s, hk, "provisioner finished")
		return cwmp.Request{}, false, nil
	}
	if h.Svc == nil {
		h.endHook(s, hk, "no task service configured")
		return cwmp.Request{}, false, nil
	}
	tasks := make([]store.NewTask, 0, len(reply.Tasks))
	for _, t := range reply.Tasks {
		tasks = append(tasks, store.NewTask{Name: t.Name, Args: t.Args})
	}
	created, err := h.Svc.CreateTasks(ctx, s.DeviceID, tasks)
	if err != nil {
		h.Logger.Printf("WARN hook tasks rejected device=%s step=%d err=%v", s.DeviceID, hk.step, err)
		h.endHook(s, hk, "invalid hook tasks")
		return cwmp.Request{}, false, nil
	}
	for _, t := range created {
		hk.ids[t.ID] = true
	}
	st.queue = append(st.queue, created...)
	hk.running = true
	return cwmp.Request{}, false, nil
}

// endHook closes the step loop and records why, for the log and the device row.
func (h *Sessions) endHook(s *cwmp.Session, hk *hookState, why string) {
	if hk.done {
		return
	}
	hk.done = true
	hk.running = false
	h.Logger.Printf("hook ended device=%s steps=%d why=%q", s.DeviceID, hk.step, why)
}

// plan turns a task into its RPC steps.
func (h *Sessions) plan(st *state, t *store.Task) ([]cwmp.Request, error) {
	key := "t" + strconv.FormatInt(t.ID, 10)
	switch t.Name {
	case "get":
		var a GetArgs
		if err := json.Unmarshal(t.Args, &a); err != nil {
			return nil, err
		}
		paths, err := h.subst(st, t, a.Paths)
		if err != nil {
			return nil, err
		}
		if len(paths) == 0 {
			// No paths: read everything under the device's root (TR-069 lets
			// an empty name list mean every parameter, but CPEs disagree, so
			// ask for the root partial path instead).
			if st.root == "" {
				return nil, errors.New("device root unknown; pass at least one path")
			}
			paths = []string{st.root}
		}
		var steps []cwmp.Request
		for _, chunk := range chunkNames(paths, h.batch()) {
			steps = append(steps, cwmp.Request{Kind: cwmp.ReqGetParameterValues, Names: chunk, Tag: tag{"task", "get"}})
		}
		return steps, nil
	case "set":
		var a SetArgs
		if err := json.Unmarshal(t.Args, &a); err != nil {
			return nil, err
		}
		vals := make([]cwmp.ParamValue, len(a.Values))
		names := make([]string, len(a.Values))
		for i, v := range a.Values {
			p, err := h.subst(st, t, []string{v[0]})
			if err != nil {
				return nil, err
			}
			val := v[1]
			vals[i] = cwmp.ParamValue{Name: p[0], Value: val, Type: v[2]}
			names[i] = p[0]
		}
		return []cwmp.Request{
			{Kind: cwmp.ReqGetParameterValues, Names: names, Tag: tag{"task", "prev"}},
			{Kind: cwmp.ReqSetParameterValues, Values: vals, Key: key, Tag: tag{"task", "set"}},
		}, nil
	case "add_object", "delete_object":
		var a ObjectArgs
		if err := json.Unmarshal(t.Args, &a); err != nil {
			return nil, err
		}
		p, err := h.subst(st, t, []string{a.Path})
		if err != nil {
			return nil, err
		}
		kind := cwmp.ReqAddObject
		if t.Name == "delete_object" {
			kind = cwmp.ReqDeleteObject
		}
		return []cwmp.Request{{Kind: kind, Path: p[0], Key: key, Tag: tag{"task", "obj"}}}, nil
	case "reboot":
		return []cwmp.Request{{Kind: cwmp.ReqReboot, Key: key, Tag: tag{"task", "reboot"}}}, nil
	case "reset":
		return []cwmp.Request{{Kind: cwmp.ReqFactoryReset, Tag: tag{"task", "reset"}}}, nil
	case "ping":
		var a PingArgs
		if err := json.Unmarshal(t.Args, &a); err != nil {
			return nil, err
		}
		obj, err := pingObject(st.root)
		if err != nil {
			return nil, err
		}
		return []cwmp.Request{{
			Kind:   cwmp.ReqSetParameterValues,
			Values: pingSet(obj, a),
			Key:    key,
			Tag:    tag{"task", "diagset"},
		}}, nil
	case "download_test", "upload_test":
		obj, err := transferObject(st.root, t.Name)
		if err != nil {
			return nil, err
		}
		_, hasConns := st.dev.Params[obj+"NumberOfConnections"]
		var vals []cwmp.ParamValue
		if t.Name == "download_test" {
			var a DownloadArgs
			if err := json.Unmarshal(t.Args, &a); err != nil {
				return nil, err
			}
			vals = transferSet(obj, "DownloadURL", a.URL, 0, a.Interface, a.DSCP, a.EthernetPriority, a.Connections, hasConns)
		} else {
			var a UploadArgs
			if err := json.Unmarshal(t.Args, &a); err != nil {
				return nil, err
			}
			vals = transferSet(obj, "UploadURL", a.URL, a.FileLength, a.Interface, a.DSCP, a.EthernetPriority, a.Connections, hasConns)
		}
		return []cwmp.Request{{
			Kind:   cwmp.ReqSetParameterValues,
			Values: vals,
			Key:    key,
			Tag:    tag{"task", "diagset"},
		}}, nil
	}
	return nil, fmt.Errorf("task %q is not supported yet", t.Name)
}

// isRootGet reports whether a get reads the whole tree: no paths, or exactly
// the device root partial path.
func isRootGet(st *state, t *store.Task) bool {
	if t.Name != "get" {
		return false
	}
	var a GetArgs
	if err := json.Unmarshal(t.Args, &a); err != nil {
		return false
	}
	if len(a.Paths) == 0 {
		return true
	}
	return st.root != "" && len(a.Paths) == 1 && a.Paths[0] == st.root
}

// subst replaces {instance} with the batch's last add_object result.
func (h *Sessions) subst(st *state, t *store.Task, paths []string) ([]string, error) {
	out := make([]string, len(paths))
	for i, p := range paths {
		if !strings.Contains(p, "{instance}") {
			out[i] = p
			continue
		}
		n, ok := 0, false
		if t.BatchID != nil {
			n, ok = st.instance[*t.BatchID]
		}
		if !ok {
			return nil, errors.New("{instance} used without an earlier add_object in the batch")
		}
		out[i] = strings.ReplaceAll(p, "{instance}", strconv.Itoa(n))
	}
	return out, nil
}

func (h *Sessions) Response(ctx context.Context, s *cwmp.Session, req cwmp.Request, m *cwmp.Message) error {
	st := h.st(s)
	tg, _ := req.Tag.(tag)

	if tg.kind == "cr" {
		if m.Kind == cwmp.KindFault {
			h.Logger.Printf("WARN set connection-request credentials failed device=%s fault_code=%d fault=%q",
				s.DeviceID, m.Fault.FaultCode, m.Fault.FaultString)
			return h.Store.SetLastFault(ctx, s.DeviceID, faultJSON(m.Fault.FaultCode, m.Fault.FaultString, 0))
		}
		h.Logger.Printf("connection-request credentials set device=%s", s.DeviceID)
		return h.Store.SetCRCredentials(ctx, s.DeviceID, st.crUser, st.crPass)
	}

	if tg.kind == "hook" {
		now := time.Now().UTC()
		cache := map[string]store.Param{}
		for _, p := range m.GetParameterValuesResponse.Params {
			st.hook.values[p.Name] = hook.Param{Value: p.Value, Type: p.Type}
			cache[p.Name] = store.Param{Value: p.Value, Type: p.Type, UpdatedAt: &now}
		}
		return h.Store.MergeParams(ctx, s.DeviceID, cache)
	}

	t := st.cur
	if t == nil {
		return nil
	}
	if m.Kind == cwmp.KindFault {
		st.steps = nil
		st.cur = nil
		if tg.step == "diagget" {
			st.diag = nil // the read failed; the task fails and frees the slot
		}
		return h.fault(ctx, s, t, m.Fault)
	}

	now := time.Now().UTC()
	switch tg.step {
	case "prev":
		st.prev = map[string][2]string{}
		for _, p := range m.GetParameterValuesResponse.Params {
			st.prev[p.Name] = [2]string{p.Value, p.Type}
		}
		b, _ := json.Marshal(st.prev)
		return h.Store.SetTaskPrev(ctx, t.ID, b)
	case "get":
		cache := make(map[string]store.Param, len(m.GetParameterValuesResponse.Params))
		for _, p := range m.GetParameterValuesResponse.Params {
			cache[p.Name] = store.Param{Value: p.Value, Type: p.Type, UpdatedAt: &now}
		}
		if err := h.Store.MergeParams(ctx, s.DeviceID, cache); err != nil {
			return err
		}
		// Count every chunk: len(cache) alone is only the last response.
		st.got += len(cache)
		if len(st.steps) > 0 {
			return nil // more chunks of the same get
		}
		if isRootGet(st, t) {
			// The cache now holds the whole tree; no automatic read next session.
			if err := h.Store.MarkTreeRead(ctx, s.DeviceID); err != nil {
				return err
			}
			at := time.Now().UTC()
			st.dev.TreeReadAt = &at
		}
		return h.done(ctx, s, t, map[string]any{"count": st.got})
	case "set":
		status := m.SetParameterValuesResponse.Status
		cache := map[string]store.Param{}
		for _, v := range req.Values {
			cache[v.Name] = store.Param{Value: v.Value, Type: v.Type, UpdatedAt: &now}
		}
		if err := h.Store.MergeParams(ctx, s.DeviceID, cache); err != nil {
			return err
		}
		if status == 1 {
			if err := h.Store.SetPendingReboot(ctx, s.DeviceID, true); err != nil {
				return err
			}
		}
		return h.done(ctx, s, t, map[string]any{"status": status})
	case "obj":
		res := map[string]any{}
		if m.Kind == cwmp.KindAddObjectResponse {
			n := m.AddObjectResponse.InstanceNumber
			res["instance"], res["status"] = n, m.AddObjectResponse.Status
			if t.BatchID != nil {
				st.instance[*t.BatchID] = n
			}
		} else {
			res["status"] = m.DeleteObjectResponse.Status
		}
		return h.done(ctx, s, t, res)
	case "diagset":
		// Cache what was written, as a set does, so the tree shows the request.
		if err := h.Store.MergeParams(ctx, s.DeviceID, paramCache(req.Values, now)); err != nil {
			return err
		}
		b, _ := json.Marshal(map[string]any{"phase": "requested"})
		if err := h.Store.SetTaskResult(ctx, t.ID, b); err != nil {
			return err
		}
		st.cur = nil
		st.diag = t
		st.diagReady = false
		h.Logger.Printf("diagnostic requested device=%s task=%d name=%s", s.DeviceID, t.ID, t.Name)
		return nil
	case "diagget":
		st.cur = nil
		st.diag = nil
		// The result read refreshes the cached object, so the tree stops
		// showing "Requested" once the test is over.
		if err := h.Store.MergeParams(ctx, s.DeviceID, paramCache(m.GetParameterValuesResponse.Params, now)); err != nil {
			return err
		}
		state, ok, res, err := diagResult(st.root, t.Name, m.GetParameterValuesResponse.Params)
		if err != nil {
			return h.fail(ctx, s, t, 0, err.Error())
		}
		b, _ := json.Marshal(res)
		if ok {
			h.Logger.Printf("diagnostic done device=%s task=%d name=%s", s.DeviceID, t.ID, t.Name)
			return h.Store.FinishTask(ctx, t.ID, "done", b, nil, "")
		}
		if state == "" {
			state = "diagnostics did not report a state"
		}
		if err := h.Store.FinishTask(ctx, t.ID, "failed", b, nil, state); err != nil {
			return err
		}
		if err := h.Store.SetLastFault(ctx, s.DeviceID, faultJSON(0, state, t.ID)); err != nil {
			return err
		}
		if t.BatchID != nil {
			h.skipBatch(s, t)
			return h.Store.CancelBatchRest(ctx, *t.BatchID, t.BatchSeq)
		}
		return nil
	case "reboot", "reset":
		return h.done(ctx, s, t, map[string]any{})
	}
	return nil
}

func (h *Sessions) done(ctx context.Context, s *cwmp.Session, t *store.Task, result map[string]any) error {
	st := h.st(s)
	st.cur = nil
	b, _ := json.Marshal(result)
	if st.hook != nil && st.hook.ids[t.ID] {
		st.hook.results = append(st.hook.results, hook.Result{
			Name: t.Name, Status: "done", Result: b,
		})
	}
	h.Logger.Printf("task done device=%s task=%d name=%s", s.DeviceID, t.ID, t.Name)
	return h.Store.FinishTask(ctx, t.ID, "done", b, nil, "")
}

// fault applies the retry policy of §6.
func (h *Sessions) fault(ctx context.Context, s *cwmp.Session, t *store.Task, f cwmp.Fault) error {
	retryable := f.FaultCode == 9002 || f.FaultCode == 9004
	if retryable && t.Attempts < h.maxAttempts() && idempotent(t.Name) {
		h.Logger.Printf("WARN task fault, will retry device=%s task=%d fault_code=%d",
			s.DeviceID, t.ID, f.FaultCode)
		h.st(s).stop = true // retry on the next wake, not in this session
		return h.Store.RequeueTask(ctx, t.ID)
	}
	msg := f.FaultString
	for _, pf := range f.SetParameterValuesFault {
		msg += fmt.Sprintf("; %s: %d %s", pf.ParameterName, pf.FaultCode, pf.FaultString)
	}
	return h.fail(ctx, s, t, f.FaultCode, msg)
}

func (h *Sessions) fail(ctx context.Context, s *cwmp.Session, t *store.Task, code int, msg string) error {
	if st := h.st(s); st.hook != nil && st.hook.ids[t.ID] {
		var fc *int
		if code != 0 {
			fc = &code
		}
		st.hook.results = append(st.hook.results, hook.Result{
			Name: t.Name, Status: "failed", FaultCode: fc, Fault: msg,
		})
	}
	h.Logger.Printf("WARN task failed device=%s task=%d name=%s fault_code=%d fault=%q",
		s.DeviceID, t.ID, t.Name, code, msg)
	var fc *int
	if code != 0 {
		fc = &code
	}
	if err := h.Store.FinishTask(ctx, t.ID, "failed", nil, fc, msg); err != nil {
		return err
	}
	if err := h.Store.SetLastFault(ctx, s.DeviceID, faultJSON(code, msg, t.ID)); err != nil {
		return err
	}
	if t.BatchID != nil {
		h.skipBatch(s, t)
		return h.Store.CancelBatchRest(ctx, *t.BatchID, t.BatchSeq)
	}
	return nil
}

func (h *Sessions) skipBatch(s *cwmp.Session, t *store.Task) {
	if t.BatchID != nil {
		h.st(s).dead[*t.BatchID] = true
	}
}

func (h *Sessions) Close(s *cwmp.Session, inflight *cwmp.Request) {
	st, ok := s.Data.(*state)
	if !ok || st.cur == nil {
		return
	}
	t := st.cur
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var tg tag
	if inflight != nil {
		tg, _ = inflight.Tag.(tag)
	}
	var err error
	if isDiag(t.Name) {
		var ph struct {
			Phase string `json:"phase"`
		}
		json.Unmarshal(t.Result, &ph)
		if ph.Phase == "requested" || (inflight != nil && tg.step == "diagget") {
			// The result read was lost; stay waiting for the next event 8 or
			// expiry rather than re-requesting a test the device already ran.
			return
		}
		// The start SPV is safe to resend: it just re-requests.
		err = h.Store.RequeueTask(ctx, t.ID)
	} else if inflight == nil || tg.step == "prev" || idempotent(t.Name) {
		// Nothing irreversible was sent (or it is safe to resend): run again later.
		err = h.Store.RequeueTask(ctx, t.ID)
	} else {
		h.Logger.Printf("WARN session lost mid-RPC; task outcome unknown device=%s task=%d name=%s",
			s.DeviceID, t.ID, t.Name)
		err = h.Store.FinishTask(ctx, t.ID, "unknown", nil, nil, "session ended before the device answered")
		if err == nil && t.BatchID != nil {
			err = h.Store.CancelBatchRest(ctx, *t.BatchID, t.BatchSeq)
		}
	}
	if err != nil {
		h.Logger.Printf("ERROR close session device=%s task=%d err=%v", s.DeviceID, t.ID, err)
	}
}

// idempotent tasks are safe to resend after a lost response (§5).
func idempotent(name string) bool {
	return slices.Contains([]string{"get", "set", "delete_object"}, name)
}

func (h *Sessions) batch() int {
	if h.GPVBatch > 0 {
		return h.GPVBatch
	}
	return 32
}

func (h *Sessions) maxAttempts() int {
	if h.MaxAttempts > 0 {
		return h.MaxAttempts
	}
	return 5
}

// chunkNames batches exact names; a partial path (trailing ".") goes alone,
// since the device expands it.
func chunkNames(paths []string, n int) [][]string {
	var out [][]string
	var cur []string
	for _, p := range paths {
		if strings.HasSuffix(p, ".") {
			out = append(out, []string{p})
			continue
		}
		cur = append(cur, p)
		if len(cur) == n {
			out, cur = append(out, cur), nil
		}
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

func paramCache(params []cwmp.ParamValue, at time.Time) map[string]store.Param {
	cache := make(map[string]store.Param, len(params))
	for _, p := range params {
		cache[p.Name] = store.Param{Value: p.Value, Type: p.Type, UpdatedAt: &at}
	}
	return cache
}

func faultJSON(code int, msg string, taskID int64) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"code": code, "string": msg, "task_id": taskID, "at": time.Now().UTC()})
	return b
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

package atif

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"
)

// Consolidate reads an ATIF v2.0 events document and writes the trajectories
// document it consolidates to: one trajectory row and its numbered steps for
// the main line of the session, plus a sibling trajectory for each line of
// history a rewind, retry or branch switch left behind.
//
// It follows the Stream Consolidation Algorithm of the v2.0 spec. Tool results
// are merged into the action that requested them, model responses split over
// several events are folded into one step, and the derived fields a
// trajectories document requires (step numbers, part types, times, final
// metrics) are filled in.
//
// It is written for the documents EventWriter produces. Fields this package
// has no type for are not carried over from a document another writer made.
func Consolidate(r io.Reader, w io.Writer) error {
	doc, err := readEvents(r)
	if err != nil {
		return err
	}

	var trajectories []*foldedTrajectory
	for _, id := range doc.order {
		trajectories = append(trajectories, doc.graphs[id].fold()...)
	}

	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)

	sessions := sessionRecords(trajectories)
	manifest := &DocumentManifest{Sessions: sessions}
	for _, t := range trajectories {
		manifest.Trajectories = append(manifest.Trajectories, t.manifestRecord())
	}
	records := []Record{{Type: RecordMeta, Meta: &DocumentMeta{
		SchemaVersion: SchemaVersionV2,
		DocumentType:  DocumentTrajectories,
		CreateTime:    formatTime(time.Now()),
		Manifest:      manifest,
	}}}
	records = append(records, sessions...)
	for _, t := range trajectories {
		records = append(records, t.record())
		for _, s := range t.steps {
			records = append(records, Record{
				Type: RecordStep, SessionID: t.sessionID, TrajectoryID: t.id, Step: s.export(),
			})
		}
	}
	for _, rec := range records {
		if err := enc.Encode(rec); err != nil {
			return fmt.Errorf("atif: writing %s record: %w", rec.Type, err)
		}
	}
	// Extension records pass through untouched.
	for _, raw := range doc.extensions {
		if _, err := w.Write(append(raw, '\n')); err != nil {
			return fmt.Errorf("atif: writing extension record: %w", err)
		}
	}
	return nil
}

// DocumentManifest is the index a trajectories document carries in its meta
// line, so a reader can list what the document holds without scanning it.
type DocumentManifest struct {
	Sessions     []Record `json:"sessions,omitempty"`
	Trajectories []Record `json:"trajectories,omitempty"`
}

// eventsDoc is a parsed events document: one event graph per trajectory, in
// the order the trajectories first appear.
type eventsDoc struct {
	graphs     map[string]*eventGraph
	order      []string
	extensions [][]byte
}

// readEvents parses an events document. A line that does not parse, or whose
// type is unknown, is skipped, as the spec requires of readers: a crash can
// leave a partial last line, and later minor versions may add record types.
func readEvents(r io.Reader) (*eventsDoc, error) {
	doc := &eventsDoc{graphs: make(map[string]*eventGraph)}
	// Lines are read whole however long they are; a tool result can be large.
	br := bufio.NewReaderSize(r, 64*1024)
	first := true
	for {
		line, readErr := br.ReadBytes('\n')
		line = bytes.TrimSpace(line)
		if len(line) > 0 {
			var rec Record
			parsed := json.Unmarshal(line, &rec) == nil
			if first {
				first = false
				if !parsed || rec.Type != RecordMeta || rec.Meta == nil {
					return nil, errors.New("atif: the first line is not a meta record")
				}
				if rec.Meta.DocumentType != DocumentEvents {
					return nil, fmt.Errorf("atif: document type is %q, want %q", rec.Meta.DocumentType, DocumentEvents)
				}
			} else if parsed {
				doc.add(rec, line)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, fmt.Errorf("atif: reading events: %w", readErr)
		}
	}
	if first {
		return nil, errors.New("atif: the events document is empty")
	}
	return doc, nil
}

func (d *eventsDoc) add(rec Record, raw []byte) {
	switch rec.Type {
	case RecordExtension:
		d.extensions = append(d.extensions, slices.Clone(raw))
	case RecordEvent:
		if rec.Event == nil || rec.TrajectoryID == "" || rec.Event.EventID == "" {
			return
		}
		g, ok := d.graphs[rec.TrajectoryID]
		if !ok {
			g = newEventGraph(rec.TrajectoryID)
			d.graphs[rec.TrajectoryID] = g
			d.order = append(d.order, rec.TrajectoryID)
		}
		if g.sessionID == "" {
			g.sessionID = rec.SessionID
		}
		g.add(rec.Event)
	}
}

// node is one step or action event in a trajectory's event graph. prev is the
// event it continues from.
type node struct {
	ev   *TrajectoryEvent
	prev *node
}

// tip is the last event of a line of history the session moved away from.
type tip struct {
	leaf   *node
	reason string
}

// eventGraph is phase 1 of consolidation: events linked to their
// predecessors, so that a branch jump can leave earlier events off the trunk.
type eventGraph struct {
	id        string
	sessionID string
	base      TrajectoryInfo
	nodes     map[string]*node
	head      *node
	displaced []*tip
	// declared maps an action to the event that first declared it.
	declared map[string]*node
}

func newEventGraph(id string) *eventGraph {
	return &eventGraph{id: id, nodes: make(map[string]*node), declared: make(map[string]*node)}
}

func (g *eventGraph) add(ev *TrajectoryEvent) {
	if _, dup := g.nodes[ev.EventID]; dup {
		return
	}
	switch {
	case ev.Trajectory != nil:
		mergeTrajectoryInfo(&g.base, ev.Trajectory)
	case ev.Action != nil:
		g.addAction(ev)
	case ev.Step != nil:
		g.addStep(ev)
	}
}

func (g *eventGraph) addStep(ev *TrajectoryEvent) {
	if ev.Branch != nil {
		g.jump(ev.Branch)
	}
	n := &node{ev: ev, prev: g.head}
	g.nodes[ev.EventID] = n
	g.head = n
	for i := range ev.Step.Actions {
		if id := ev.Step.Actions[i].ActionID; g.declared[id] == nil {
			g.declared[id] = n
		}
	}
}

// jump moves the head to the event a branch continues from, remembering the
// line of history it leaves. An unknown target falls back to linear chaining.
func (g *eventGraph) jump(b *EventBranch) {
	var target *node
	if b.AfterEventID != nil {
		t, ok := g.nodes[*b.AfterEventID]
		if !ok {
			return
		}
		target = t
	}
	if g.head != nil && g.head != target {
		g.displaced = append(g.displaced, &tip{leaf: g.head, reason: b.Reason})
	}
	g.head = target
}

// addAction links an action event. A result for an action declared on a
// displaced line extends that line rather than the trunk.
func (g *eventGraph) addAction(ev *TrajectoryEvent) {
	n := &node{ev: ev}
	g.nodes[ev.EventID] = n
	decl := g.declared[ev.Action.ActionID]
	if decl == nil {
		g.declared[ev.Action.ActionID] = n
	} else if len(g.displaced) > 0 && !onChain(g.head, decl) {
		for _, t := range g.displaced {
			if onChain(t.leaf, decl) {
				n.prev, t.leaf = t.leaf, n
				return
			}
		}
	}
	n.prev = g.head
	g.head = n
}

func onChain(from, target *node) bool {
	for n := from; n != nil; n = n.prev {
		if n == target {
			return true
		}
	}
	return false
}

// fold is phases 1 (extraction) and 2 (folding): it returns the trunk
// followed by one trajectory per displaced line.
func (g *eventGraph) fold() []*foldedTrajectory {
	owner := make(map[*node]*foldedTrajectory)
	chain := func(leaf *node) (events []*node, fork *node) {
		for n := leaf; n != nil; n = n.prev {
			if owner[n] != nil {
				return events, n
			}
			events = append(events, n)
		}
		return events, nil
	}

	trunkEvents, _ := chain(g.head)
	slices.Reverse(trunkEvents)
	trunk := &foldedTrajectory{id: g.id, sessionID: g.sessionID, info: g.base}
	for _, n := range trunkEvents {
		owner[n] = trunk
	}
	trunk.foldEvents(trunkEvents, 1)
	if g.base.ParentTrajectoryID != "" {
		// The parent lives in another document, so only its ID is known.
		trunk.info.AncestorTrajectoryIDs = []string{g.base.ParentTrajectoryID}
		trunk.info.TrajectoryDepth = new(1)
	} else {
		trunk.info.AncestorTrajectoryIDs = []string{}
		trunk.info.TrajectoryDepth = new(0)
	}
	out := []*foldedTrajectory{trunk}

	counts := make(map[string]int)
	for _, t := range g.displaced {
		events, fork := chain(t.leaf)
		if len(events) == 0 {
			continue
		}
		slices.Reverse(events)
		parent := trunk
		if fork != nil {
			parent = owner[fork]
		}
		child := &foldedTrajectory{sessionID: g.sessionID}
		for _, n := range events {
			owner[n] = child
		}
		// Shared metadata is inherited; lineage and outcome are the child's own.
		child.info = TrajectoryInfo{
			Version:      g.base.Version,
			Title:        g.base.Title,
			Agent:        g.base.Agent,
			Environments: g.base.Environments,
			Extensions:   g.base.Extensions,
		}
		first := 1
		if fork != nil {
			child.info.ParentEventID = fork.ev.EventID
			if stepID, ok := parent.stepOf(fork.ev.EventID); ok {
				child.info.ParentStepID = new(stepID)
				child.info.ParentStepsExcluded = new(true)
				first = stepID + 1
			}
		}
		child.foldEvents(events, first)

		reason := t.reason
		if reason == "" {
			reason = "rewind"
			if len(child.steps) == 1 && child.steps[0].Source == "agent" {
				reason = "retry"
			}
		}
		counts[parent.id+"#"+reason]++
		child.id = fmt.Sprintf("%s#%s-%d", parent.id, reason, counts[parent.id+"#"+reason])
		child.info.ParentTrajectoryID = parent.id
		child.info.ParentReason = reason
		child.info.AncestorTrajectoryIDs = append(slices.Clone(parent.info.AncestorTrajectoryIDs), parent.id)
		child.info.TrajectoryDepth = new(len(child.info.AncestorTrajectoryIDs))
		child.info.Status = branchStatus(child.steps)
		parent.info.ChildTrajectoryIDs = append(parent.info.ChildTrajectoryIDs, child.id)
		out = append(out, child)
	}
	for _, t := range out {
		t.finish()
	}
	return out
}

// branchStatus derives the outcome of a line of history from how its last
// step ended.
func branchStatus(steps []*foldedStep) string {
	if len(steps) == 0 {
		return ""
	}
	switch steps[len(steps)-1].StopReason {
	case stopCancelled:
		return stopCancelled
	case stopErrored:
		return "failed"
	case stopCompleted:
		return "completed"
	}
	return ""
}

// foldedStep is a step under construction. Its actions are held by pointer so
// a later result can update one in place.
type foldedStep struct {
	StepV2
	actions    []*Action
	responseID string
	end        time.Time
}

func (s *foldedStep) export() *StepV2 {
	out := s.StepV2
	out.Actions = make([]Action, len(s.actions))
	for i, a := range s.actions {
		out.Actions[i] = *a
	}
	return &out
}

// foldedTrajectory is one consolidated trajectory.
type foldedTrajectory struct {
	id        string
	sessionID string
	info      TrajectoryInfo
	steps     []*foldedStep
	// eventStep maps every folded event to the step it landed in.
	eventStep map[string]int
}

func (t *foldedTrajectory) stepOf(eventID string) (int, bool) {
	id, ok := t.eventStep[eventID]
	return id, ok
}

// Turn machine states.
const (
	turnIdle = iota
	turnGenerating
	turnObserved
)

// foldEvents is phase 2: it folds a linear run of step and action events into
// numbered steps, the first of which is numbered firstStepID.
func (t *foldedTrajectory) foldEvents(events []*node, firstStepID int) {
	t.eventStep = make(map[string]int)
	actions := make(map[string]*Action)
	actionStep := make(map[string]*foldedStep)
	byResponse := make(map[string]*foldedStep)
	var current *foldedStep
	state := turnIdle

	open := func(source string) *foldedStep {
		s := &foldedStep{}
		s.Source = source
		s.StepID = new(firstStepID + len(t.steps))
		t.steps = append(t.steps, s)
		return s
	}
	merge := func(s *foldedStep, ev *TrajectoryEvent, slice *StepV2) {
		s.absorb(ev, slice)
		t.eventStep[ev.EventID] = *s.StepID
		for _, a := range s.actions {
			if actions[a.ActionID] == nil {
				actions[a.ActionID] = a
				actionStep[a.ActionID] = s
			}
		}
		if ev.ResponseID != "" {
			byResponse[ev.ResponseID] = s
		}
	}

	for _, n := range events {
		ev := n.ev
		slice := ev.Step
		if ev.Action != nil {
			if existing := actions[ev.Action.ActionID]; existing != nil {
				// R2: a result updates the action that requested it.
				owner := actionStep[ev.Action.ActionID]
				updateAction(existing, owner, ev)
				t.eventStep[ev.EventID] = *owner.StepID
				if owner == current {
					state = turnObserved
				}
				continue
			}
			// A standalone action declaration folds like an agent step that
			// requested it.
			declared := *ev.Action
			slice = &StepV2{
				Source:  "agent",
				Actions: []Action{declared},
				Content: []Part{{ActionID: declared.ActionID}},
			}
		}

		switch {
		case slice.Source != "agent":
			// R3/R4: user and system steps always stand alone.
			merge(open(slice.Source), ev, slice)
			current, state = nil, turnIdle
		case ev.ResponseID != "" && byResponse[ev.ResponseID] != nil:
			// R5: another slice of a response already seen.
			merge(byResponse[ev.ResponseID], ev, slice)
		case onlyLateFields(slice):
			// R9: late metrics or stop reason for the most recent agent step.
			if last := t.lastAgentStep(); last != nil {
				merge(last, ev, slice)
			}
		case state == turnGenerating && current != nil && ev.ResponseID == "" && current.StopReason == "":
			// R7: the response is still being generated.
			merge(current, ev, slice)
		default:
			// R6/R8/R10: a new model response.
			current = open("agent")
			merge(current, ev, slice)
			state = turnGenerating
		}
	}
}

func (t *foldedTrajectory) lastAgentStep() *foldedStep {
	for i := len(t.steps) - 1; i >= 0; i-- {
		if t.steps[i].Source == "agent" {
			return t.steps[i]
		}
	}
	return nil
}

func onlyLateFields(s *StepV2) bool {
	return len(s.Content) == 0 && len(s.Actions) == 0 && s.Compaction == nil && s.Error == nil &&
		(s.Metrics != nil || s.StopReason != "")
}

// absorb merges one event's step slice into the step.
func (s *foldedStep) absorb(ev *TrajectoryEvent, slice *StepV2) {
	s.EventIDs = append(s.EventIDs, ev.EventID)
	if s.StartTime == "" {
		s.StartTime = ev.Timestamp
	}
	s.advance(ev.Timestamp)
	if ev.ResponseID != "" {
		s.responseID = ev.ResponseID
	}

	for _, p := range slice.Content {
		p.Type = partType(p)
		s.Content = append(s.Content, p)
	}
	for i := range slice.Actions {
		a := slice.Actions[i]
		a.EventIDs = append(a.EventIDs, ev.EventID)
		a.Canonical = canonicalWithType(a.Canonical)
		s.actions = append(s.actions, &a)
	}
	// Metrics are a snapshot: a later slice of the same response replaces
	// the counts an earlier one reported.
	if slice.Metrics != nil {
		m := *slice.Metrics
		s.Metrics = &m
	}
	if s.Metrics != nil && s.responseID != "" {
		s.Metrics.ResponseID = s.responseID
	}
	if slice.StopReason != "" {
		s.StopReason = slice.StopReason
	}
	if slice.Model != nil {
		s.Model = slice.Model
	}
	if slice.Error != nil {
		s.Error = slice.Error
	}
	if slice.Compaction != nil {
		s.Compaction = slice.Compaction
	}
	if len(slice.Extensions) > 0 {
		if s.Extensions == nil {
			s.Extensions = make(map[string]any, len(slice.Extensions))
		}
		maps.Copy(s.Extensions, slice.Extensions)
	}
}

// advance moves the step's end time forward to ts if ts is later.
func (s *foldedStep) advance(ts string) {
	at, ok := parseTime(ts)
	if !ok {
		return
	}
	if s.EndTime == "" || at.After(s.end) {
		s.EndTime, s.end = ts, at
	}
}

// updateAction merges a result event into the action it answers.
func updateAction(a *Action, owner *foldedStep, ev *TrajectoryEvent) {
	update := ev.Action
	a.EventIDs = append(a.EventIDs, ev.EventID)
	for _, p := range update.Output {
		p.Type = partType(p)
		a.Output = append(a.Output, p)
	}
	if update.Canonical != nil {
		a.Canonical = canonicalWithType(mergeCanonical(a.Canonical, update.Canonical))
	}
	if update.Error != nil {
		a.Error = update.Error
		a.Errored = new(true)
	} else if update.Errored != nil && *update.Errored {
		a.Errored = new(true)
	}
	if update.EndTime == "" && len(update.Output) == 0 {
		return
	}
	end := update.EndTime
	if end == "" {
		end = ev.Timestamp
	}
	if later(end, a.EndTime) {
		a.EndTime = end
	}
	owner.advance(a.EndTime)
}

// canonicalWithType adds the derived discriminator a trajectories document
// carries: the name of the canonical kind the overlay holds.
func canonicalWithType(c map[string]any) map[string]any {
	if c == nil {
		return nil
	}
	for key, value := range c {
		switch key {
		case "type", "reason", "mcp", "extensions":
			continue
		}
		fields, isKind := value.(map[string]any)
		if !isKind {
			continue
		}
		c["type"] = key
		if key == canonMulti {
			// A batch holds overlays of its own, each needing its type.
			nested, _ := fields["actions"].([]any)
			for _, n := range nested {
				if overlay, ok := n.(map[string]any); ok {
					canonicalWithType(overlay)
				}
			}
		}
		return c
	}
	if _, ok := c["mcp"]; ok {
		c["type"] = "mcp_tool"
	}
	return c
}

// finish fills in the trajectory's derived fields once its steps are final.
func (t *foldedTrajectory) finish() {
	for _, s := range t.steps {
		if c := s.Compaction; c != nil {
			if id, ok := t.stepOf(c.EventIDStart); ok {
				c.StepIDStart = new(id)
			}
			if id, ok := t.stepOf(c.EventIDEnd); ok {
				c.StepIDEnd = new(id)
			}
		}
	}
	t.info.StepCount = new(len(t.steps))
	if len(t.steps) > 0 {
		t.info.FirstStepID = t.steps[0].StepID
		t.info.StartTime = t.steps[0].StartTime
		t.info.EndTime = t.steps[0].EndTime
		for _, s := range t.steps[1:] {
			if later(s.EndTime, t.info.EndTime) {
				t.info.EndTime = s.EndTime
			}
		}
	}
	t.info.FinalMetrics = sumMetrics(t.steps, t.info.StartTime, t.info.EndTime)
}

func (t *foldedTrajectory) record() Record {
	info := t.info
	return Record{Type: RecordTrajectory, SessionID: t.sessionID, TrajectoryID: t.id, Trajectory: &info}
}

// manifestRecord is the trajectory's entry in the meta line's manifest: its
// identity, lineage and extent, without the derived lineage helpers or
// metrics the full row carries.
func (t *foldedTrajectory) manifestRecord() Record {
	return Record{Type: RecordTrajectory, SessionID: t.sessionID, TrajectoryID: t.id, Trajectory: &TrajectoryInfo{
		ParentTrajectoryID:  t.info.ParentTrajectoryID,
		ParentReason:        t.info.ParentReason,
		ParentStepID:        t.info.ParentStepID,
		ParentStepsExcluded: t.info.ParentStepsExcluded,
		Status:              t.info.Status,
		StartTime:           t.info.StartTime,
		EndTime:             t.info.EndTime,
		StepCount:           t.info.StepCount,
		FirstStepID:         t.info.FirstStepID,
		Agent:               manifestAgent(t.info.Agent),
	}}
}

// manifestAgent reduces agent metadata to what the manifest names: the agent
// and its model.
func manifestAgent(a *AgentMetadata) *AgentMetadata {
	if a == nil {
		return nil
	}
	out := &AgentMetadata{Name: a.Name}
	if a.Model != nil && a.Model.Name != "" {
		out.Model = &ModelMetadata{Name: a.Model.Name}
	}
	return out
}

// sessionRecords builds one session row per session, spanning every
// trajectory recorded under it, displaced lines included.
func sessionRecords(trajectories []*foldedTrajectory) []Record {
	type span struct {
		steps      []*foldedStep
		start, end string
	}
	spans := make(map[string]*span)
	var order []string
	for _, t := range trajectories {
		if t.sessionID == "" {
			continue
		}
		s, ok := spans[t.sessionID]
		if !ok {
			s = &span{}
			spans[t.sessionID] = s
			order = append(order, t.sessionID)
		}
		s.steps = append(s.steps, t.steps...)
		if t.info.StartTime != "" && (s.start == "" || later(s.start, t.info.StartTime)) {
			s.start = t.info.StartTime
		}
		if later(t.info.EndTime, s.end) {
			s.end = t.info.EndTime
		}
	}
	records := make([]Record, 0, len(order))
	for _, id := range order {
		s := spans[id]
		records = append(records, Record{Type: RecordSession, SessionID: id, Session: &SessionInfo{
			StartTime:    s.start,
			EndTime:      s.end,
			FinalMetrics: sumMetrics(s.steps, s.start, s.end),
		}})
	}
	return records
}

// sumMetrics totals the usage of steps. A token total is present when at
// least one step reported that count; the cost total only when every model
// call reported a cost, since a partial sum would read as the whole bill.
func sumMetrics(steps []*foldedStep, start, end string) *FinalMetrics {
	fm := &FinalMetrics{TotalSteps: new(len(steps))}
	calls, priced := 0, 0
	var cost float64
	sources := make(map[string]bool)
	add := func(total **int64, v *int64) {
		if v == nil {
			return
		}
		if *total == nil {
			*total = new(int64(0))
		}
		**total += *v
	}
	for _, s := range steps {
		if s.Source != "agent" {
			continue
		}
		calls++
		m := s.Metrics
		if m == nil {
			continue
		}
		add(&fm.TotalInputTokens, m.InputTokens)
		add(&fm.TotalOutputTokens, m.OutputTokens)
		add(&fm.TotalCacheReadTokens, m.CacheReadTokens)
		add(&fm.TotalCacheWriteTokens, m.CacheWriteTokens)
		add(&fm.TotalReasoningTokens, m.ReasoningTokens)
		if m.CostUSD != nil {
			priced++
			cost += *m.CostUSD
			sources[m.CostSource] = true
		}
	}
	fm.TotalLLMCalls = new(calls)
	if calls > 0 && priced == calls {
		fm.TotalCostUSD = new(cost)
		if len(sources) == 1 {
			for source := range sources {
				fm.CostSource = source
			}
		}
	}
	if from, ok := parseTime(start); ok {
		if to, ok := parseTime(end); ok {
			fm.TotalDurationMS = new(float64(to.Sub(from)) / float64(time.Millisecond))
		}
	}
	return fm
}

// mergeTrajectoryInfo applies a trajectory patch: fields the patch sets
// replace the accumulated value, except that agent metadata merges field by
// field so a patch naming only the model keeps the agent's name.
func mergeTrajectoryInfo(dst, patch *TrajectoryInfo) {
	set := func(d *string, v string) {
		if v != "" {
			*d = v
		}
	}
	set(&dst.ParentTrajectoryID, patch.ParentTrajectoryID)
	set(&dst.ParentReason, patch.ParentReason)
	set(&dst.ParentEventID, patch.ParentEventID)
	set(&dst.ParentActionID, patch.ParentActionID)
	set(&dst.Version, patch.Version)
	set(&dst.Title, patch.Title)
	set(&dst.Status, patch.Status)
	if patch.Error != nil {
		dst.Error = patch.Error
	}
	if len(patch.Environments) > 0 {
		dst.Environments = patch.Environments
	}
	if len(patch.Extensions) > 0 {
		if dst.Extensions == nil {
			dst.Extensions = make(map[string]any, len(patch.Extensions))
		}
		maps.Copy(dst.Extensions, patch.Extensions)
	}
	if patch.Agent == nil {
		return
	}
	if dst.Agent == nil {
		dst.Agent = &AgentMetadata{}
	} else {
		// Copy before changing: the previous value may already be shared.
		agent := *dst.Agent
		dst.Agent = &agent
	}
	set(&dst.Agent.Name, patch.Agent.Name)
	set(&dst.Agent.Version, patch.Agent.Version)
	if patch.Agent.Model != nil {
		model := ModelMetadata{}
		if dst.Agent.Model != nil {
			model = *dst.Agent.Model
		}
		set(&model.Name, patch.Agent.Model.Name)
		set(&model.Provider, patch.Agent.Model.Provider)
		dst.Agent.Model = &model
	}
}

func parseTime(ts string) (time.Time, bool) {
	if ts == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	return t, err == nil
}

// later reports whether timestamp a is after b. An empty or unparseable b is
// earlier than everything.
func later(a, b string) bool {
	at, ok := parseTime(a)
	if !ok {
		return false
	}
	bt, ok := parseTime(b)
	return !ok || at.After(bt)
}

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/runtime/modelcatalog"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/modelpicker"
	"github.com/docker/docker-agent/pkg/tools/builtin/transfertask"
)

// switchingRuntime is a durableRuntime whose agents can switch to models.
func switchingRuntime(t *testing.T, store session.Store, models map[string]*transcriptProvider, agents ...*agent.Agent) *DurableRuntime {
	t.Helper()
	configs := make(map[string]latest.ModelConfig, len(models))
	for name := range models {
		configs[name] = latest.ModelConfig{Provider: "openai", Model: name}
	}
	registry := provider.NewRegistry(map[string]provider.Factory{
		"openai": func(_ context.Context, cfg *latest.ModelConfig, _ environment.Provider, _ ...options.Opt) (provider.Provider, error) {
			if model, ok := models[cfg.Model]; ok {
				return model, nil
			}
			return nil, errors.New("no such model")
		},
	})
	rt, err := NewDurableRuntime(t.Context(), team.New(team.WithAgents(agents...)),
		WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}),
		WithModelSwitcherConfig(&modelcatalog.Config{Models: configs, ProviderRegistry: registry}))
	require.NoError(t, err)
	return rt
}

func pickerRoot(model *transcriptProvider, opts ...agent.Opt) *agent.Agent {
	return rootAgent(model, append(opts, agent.WithToolSets(modelpicker.New([]string{"chosen"})))...)
}

// calling is a model that makes the given tool calls in one answer.
func calling(calls ...tools.ToolCall) *transcriptProvider {
	return &transcriptProvider{answer: func(context.Context) chat.MessageStream {
		batch := newStreamBuilder()
		for _, call := range calls {
			batch.AddToolCallName(call.ID, call.Function.Name).AddToolCallArguments(call.ID, call.Function.Arguments)
		}
		return batch.AddToolCallStopWithUsage(1, 1).Build()
	}}
}

// neverDone is a model that is still answering when its run is cut off.
func neverDone() *transcriptProvider {
	return &transcriptProvider{answer: func(ctx context.Context) chat.MessageStream {
		return &cutOffStream{cancelled: ctx.Done()}
	}}
}

func switchCall(id string) tools.ToolCall {
	call := toolCall(id, modelpicker.ToolNameChangeModel)
	call.Function.Arguments = `{"model":"chosen"}`
	return call
}

// suspendedMidAnswer reads a run until a model that is neverDone answers, and
// suspends it there.
func suspendedMidAnswer(t *testing.T, start func(ctx context.Context) <-chan Event) {
	t.Helper()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	for ev := range start(ctx) {
		if _, answering := ev.(*AgentChoiceEvent); answering {
			cancel(ErrSuspended)
		}
	}
}

func setStoredOverrides(t *testing.T, store session.Store, id string, overrides map[string]string) {
	t.Helper()
	sess, err := store.GetSession(t.Context(), id)
	require.NoError(t, err)
	sess.ReplaceModelState(overrides, nil)
	require.NoError(t, store.UpdateSession(t.Context(), sess))
}

func storedOverrides(t *testing.T, store session.Store, id string) map[string]string {
	t.Helper()
	sess, err := store.GetSession(t.Context(), id)
	require.NoError(t, err)
	overrides, _ := sess.ModelStateSnapshot()
	return overrides
}

func overrideWarnings(events []Event) []string {
	var messages []string
	for _, ev := range events {
		if warning, ok := ev.(*WarningEvent); ok && strings.HasPrefix(warning.Message, "Failed to apply model override") {
			messages = append(messages, warning.Message)
		}
	}
	return messages
}

// watchedStore calls onUpdate after each session it stored, and onSave after
// each checkpoint it saved.
type watchedStore struct {
	session.Store
	session.RunStore

	onUpdate func()
	onSave   func(cp checkpoint)
}

func watched(t *testing.T) *watchedStore {
	t.Helper()
	sqlite := durableStore(t)
	return &watchedStore{Store: sqlite, RunStore: sqlite.(session.RunStore)}
}

func (s *watchedStore) UpdateSession(ctx context.Context, sess *session.Session) error {
	err := s.Store.UpdateSession(ctx, sess)
	if s.onUpdate != nil {
		s.onUpdate()
	}
	return err
}

func (s *watchedStore) SaveRun(ctx context.Context, sessionID string, data []byte) error {
	if err := s.RunStore.SaveRun(ctx, sessionID, data); err != nil {
		return err
	}
	if s.onSave != nil {
		var cp checkpoint
		if err := json.Unmarshal(data, &cp); err != nil {
			return err
		}
		s.onSave(cp)
	}
	return nil
}

func TestSwitchedModelSurvivesIntoANewRuntime(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	sess := session.New(session.WithUserMessage("build it"), session.WithToolsApproved(true))
	first := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": neverDone()}, pickerRoot(calling(switchCall("call_1"))))
	suspendedMidAnswer(t, func(ctx context.Context) <-chan Event { return first.RunStream(ctx, sess) })
	require.Equal(t, map[string]string{"root": "chosen"}, standsAt(t, store).Session.ModelOverrides)

	configured, chosen := &transcriptProvider{}, &transcriptProvider{}
	events := continued(t, switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen}, pickerRoot(configured)), sess.ID)

	assert.Len(t, chosen.received(), 1)
	assert.Empty(t, configured.received())
	assert.Empty(t, overrideWarnings(events))
	assert.Equal(t, map[string]string{"root": "chosen"}, storedOverrides(t, store, sess.ID))
}

// The run is suspended when the store has been told of a switch or a revert
// whose tool call has not finished.
func TestUnfinishedModelSwitchDoesNotSurvive(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		call        tools.ToolCall
		startsWith  string
		sameRuntime bool
	}{
		{name: "switch, new runtime", call: switchCall("call_1")},
		{name: "switch, same runtime", call: switchCall("call_1"), sameRuntime: true},
		{name: "revert, new runtime", call: toolCall("call_1", modelpicker.ToolNameRevertModel), startsWith: "chosen"},
		{name: "revert, same runtime", call: toolCall("call_1", modelpicker.ToolNameRevertModel), startsWith: "chosen", sameRuntime: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := watched(t)
			// Whichever model the run starts with makes the call, then answers.
			var cutOff atomic.Bool
			answer := func(ctx context.Context) chat.MessageStream {
				if cutOff.Load() {
					return newStreamBuilder().AddContent("done").AddStopWithUsage(1, 1).Build()
				}
				return calling(tt.call).answer(ctx)
			}
			build := func() (rt *DurableRuntime, root *agent.Agent, configured, chosen *transcriptProvider) {
				configured, chosen = &transcriptProvider{answer: answer}, &transcriptProvider{answer: answer}
				root = pickerRoot(configured)
				return switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen}, root), root, configured, chosen
			}
			rt, root, configured, chosen := build()
			sess := session.New(session.WithUserMessage("build it"), session.WithToolsApproved(true))
			if tt.startsWith != "" {
				require.NoError(t, rt.SetAgentModel(t.Context(), "root", tt.startsWith))
				sess.SetAgentModelOverride("root", tt.startsWith)
			}
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			switchedBefore := root.HasModelOverride()
			store.onUpdate = func() {
				if !cutOff.Load() && root.HasModelOverride() != switchedBefore {
					cutOff.Store(true)
					cancel(ErrSuspended)
				}
			}
			drain(rt.RunStream(ctx, sess))
			require.True(t, cutOff.Load())
			require.NotEqual(t, tt.startsWith, storedOverrides(t, store, sess.ID)["root"], "the store is ahead of the checkpoint")

			if !tt.sameRuntime {
				rt, root, configured, chosen = build()
			}
			before := len(configured.received()) + len(chosen.received())
			continued(t, rt, sess.ID)

			inForce, other := configured, chosen
			if tt.startsWith != "" {
				inForce, other = chosen, configured
			}
			assert.Len(t, inForce.received(), before+1)
			assert.Empty(t, other.received())
			assert.Equal(t, switchedBefore, root.HasModelOverride())
			assert.Equal(t, tt.startsWith, storedOverrides(t, store, sess.ID)["root"])
		})
	}
}

func TestCheckpointHoldsAModelSwitchOnlyWithItsCallsResult(t *testing.T) {
	t.Parallel()
	store := watched(t)
	switched, siblingDone := make(chan struct{}), make(chan struct{})
	// The sibling runs to its end while change_model is held open.
	work := tools.Tool{
		Name:       "work",
		Parameters: map[string]any{},
		Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
			<-switched
			return tools.ResultSuccess("worked"), nil
		},
	}
	root := pickerRoot(calling(switchCall("call_switch"), toolCall("call_work", "work")), agent.WithTools(work))
	var once, doneOnce sync.Once
	store.onUpdate = func() {
		if root.HasModelOverride() {
			once.Do(func() {
				close(switched)
				<-siblingDone
			})
		}
	}
	var withoutSwitch, withSwitch int
	store.onSave = func(cp checkpoint) {
		if cp.Phase != phaseTools || len(cp.Answer.Calls) == 0 {
			return
		}
		if cp.Calls["call_switch"].Progress >= toolexec.CallRecorded {
			withSwitch++
			assert.Equal(t, map[string]string{"root": "chosen"}, cp.Session.ModelOverrides)
		} else {
			withoutSwitch++
			assert.Empty(t, cp.Session.ModelOverrides)
			assert.NotNil(t, cp.Session.ModelOverrides)
		}
		if cp.Calls["call_work"].Progress == toolexec.CallFinished {
			doneOnce.Do(func() { close(siblingDone) })
		}
	}
	chosen := &transcriptProvider{}
	rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen}, root)

	drain(rt.RunStream(t.Context(), session.New(session.WithUserMessage("build it"), session.WithToolsApproved(true))))

	assert.Len(t, chosen.received(), 1)
	assert.Positive(t, withoutSwitch)
	assert.Positive(t, withSwitch)
}

// Two calls of a batch switch the same agent, and the first to switch is the
// last to get its result. The run is suspended before the batch is over.
func TestLatestOfParallelModelSwitchesSurvives(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		first      tools.ToolCall
		startsWith string
	}{
		{name: "switch, then revert", first: switchCall("call_first")},
		{name: "revert, then switch", first: toolCall("call_first", modelpicker.ToolNameRevertModel), startsWith: "chosen"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := watched(t)
			firstSwitched, secondRecorded := make(chan struct{}), make(chan struct{})
			hold := tools.Tool{
				Name:       "hold",
				Parameters: map[string]any{},
				Handler: func(ctx context.Context, _ tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				},
			}
			second := tools.Tool{Name: "switch_back", RuntimeHandler: "switch_back", Parameters: map[string]any{}}
			model := calling(tt.first, toolCall("call_second", second.Name), toolCall("call_hold", hold.Name))
			root := pickerRoot(model, agent.WithTools(second, hold))
			rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": model}, root)
			rt.toolMap[second.Name] = func(ctx context.Context, sess *session.Session, _ tools.ToolCall, events EventSink, _ tools.Runtime) (*tools.ToolCallResult, error) {
				<-firstSwitched
				return rt.setModelAndEmitInfo(ctx, sess, root, tt.startsWith, events)
			}
			sess := session.New(session.WithUserMessage("build it"), session.WithToolsApproved(true))
			if tt.startsWith != "" {
				require.NoError(t, rt.SetAgentModel(t.Context(), "root", tt.startsWith))
				sess.SetAgentModelOverride("root", tt.startsWith)
			}
			switchedBefore := root.HasModelOverride()
			var firstOnce, secondOnce sync.Once
			store.onUpdate = func() {
				if root.HasModelOverride() != switchedBefore {
					firstOnce.Do(func() {
						close(firstSwitched)
						<-secondRecorded
					})
				}
			}
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			store.onSave = func(cp checkpoint) {
				if cp.Calls["call_second"].Progress < toolexec.CallRecorded {
					return
				}
				secondOnce.Do(func() { close(secondRecorded) })
				if cp.Calls["call_first"].Progress >= toolexec.CallRecorded {
					cancel(ErrSuspended)
				}
			}
			drain(rt.RunStream(ctx, sess))
			require.Equal(t, switchedBefore, root.HasModelOverride())

			at := standsAt(t, store)
			require.Equal(t, phaseTools, at.Phase)
			require.GreaterOrEqual(t, at.Calls["call_first"].Progress, toolexec.CallRecorded)
			require.Less(t, at.Calls["call_hold"].Progress, toolexec.CallRecorded)
			assert.Equal(t, tt.startsWith, at.Session.ModelOverrides["root"])

			models := map[string]*transcriptProvider{"": {}, "chosen": {}}
			freshRoot := pickerRoot(models[""], agent.WithTools(second, hold))
			continued(t, switchingRuntime(t, store, models, freshRoot), sess.ID)

			for name, model := range models {
				if name == tt.startsWith {
					assert.Len(t, model.received(), 1)
				} else {
					assert.Empty(t, model.received(), "model %q", name)
				}
			}
		})
	}
}

func TestModelSwitchOfAnInterruptedSubAgentDoesNotSurvive(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	delegate := toolCall("call_1", transfertask.ToolNameTransferTask)
	delegate.Function.Arguments = `{"agent":"librarian","task":"find a book","expected_output":"a title"}`
	rootModel := calling(delegate)
	librarian := agent.New("librarian", "Library agent", agent.WithModel(calling(switchCall("call_2"))),
		agent.WithToolSets(modelpicker.New([]string{"chosen"})))
	root := rootAgent(rootModel, agent.WithToolSets(transfertask.New()), agent.WithSubAgents(librarian))
	rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": neverDone()}, root, librarian)
	sess := session.New(session.WithUserMessage("find a book"), session.WithToolsApproved(true))
	suspendedMidAnswer(t, func(ctx context.Context) <-chan Event { return rt.RunStream(ctx, sess) })

	require.Equal(t, map[string]string{"librarian": "chosen"}, storedOverrides(t, store, sess.ID))
	at := standsAt(t, store).Session.ModelOverrides
	assert.NotNil(t, at)
	assert.Empty(t, at)

	rootModel.answer = nil
	continued(t, rt, sess.ID)

	assert.False(t, librarian.HasModelOverride())
	assert.Empty(t, storedOverrides(t, store, sess.ID))
}

func TestCheckpointWithoutModelOverridesUsesTheStoredOnes(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	sessionID := leftAt(t, store, checkpoint{Phase: phaseModel})
	require.NotContains(t, string(recordedRuns(t, store)[0].Checkpoint), "model_overrides")
	setStoredOverrides(t, store, sessionID, map[string]string{"root": "chosen"})
	configured, chosen := &transcriptProvider{}, &transcriptProvider{}

	continued(t, switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": chosen}, rootAgent(configured)), sessionID)

	assert.Len(t, chosen.received(), 1)
	assert.Empty(t, configured.received())
}

// One runtime switches, another takes the run up and reverts, and the first
// takes it up again: neither the store nor the checkpoint tells it that its
// agent is still switched.
func TestRevertedModelIsConfiguredAgainOnEveryRuntime(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	sess := session.New(session.WithUserMessage("build it"), session.WithToolsApproved(true))
	firstModel := calling(switchCall("call_1"))
	firstRoot := pickerRoot(firstModel)
	first := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": neverDone()}, firstRoot)
	suspendedMidAnswer(t, func(ctx context.Context) <-chan Event { return first.RunStream(ctx, sess) })

	second := switchingRuntime(t, store,
		map[string]*transcriptProvider{"chosen": calling(toolCall("call_2", modelpicker.ToolNameRevertModel))}, pickerRoot(neverDone()))
	suspendedMidAnswer(t, func(ctx context.Context) <-chan Event {
		_, events, err := second.ContinueStream(ctx, sess.ID, session.WithToolsApproved(true))
		require.NoError(t, err)
		return events
	})
	require.Contains(t, string(recordedRuns(t, store)[0].Checkpoint), `"model_overrides":{}`, "no override is not the same as not recorded")
	require.True(t, firstRoot.HasModelOverride())

	firstModel.answer = nil
	continued(t, first, sess.ID)

	assert.Len(t, firstModel.received(), 2, "the switch, and the answer after the revert")
	assert.False(t, firstRoot.HasModelOverride())
	assert.Empty(t, storedOverrides(t, store, sess.ID))
}

func TestContinueStreamLeavesTheModelsOfOtherSessionsAlone(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	sessionID := leftAt(t, store, checkpoint{Phase: phaseModel, Session: sessionState{ModelOverrides: map[string]string{}}})
	setStoredOverrides(t, store, sessionID, map[string]string{"root": "chosen"})
	root := rootAgent(&transcriptProvider{})
	other := agent.New("other", "Another agent", agent.WithModel(&transcriptProvider{}))
	rt := switchingRuntime(t, store, map[string]*transcriptProvider{"chosen": {}}, root, other)
	otherSession := session.New(session.WithAgentName("other"))
	for _, a := range []*agent.Agent{root, other} {
		_, err := rt.setModelAndEmitInfo(t.Context(), otherSession, a, "chosen", NewChannelSink(make(chan Event, 8)))
		require.NoError(t, err)
	}

	continued(t, rt, sessionID)

	assert.False(t, root.HasModelOverride())
	assert.True(t, other.HasModelOverride())
}

func TestContinueStreamOptionsChooseTheModel(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ref  string
	}{
		{name: "another model", ref: "second"},
		{name: "the configured model", ref: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := durableStore(t)
			sessionID := leftAt(t, store, checkpoint{Phase: phaseModel, Session: sessionState{ModelOverrides: map[string]string{"root": "chosen"}}})
			models := map[string]*transcriptProvider{"": {}, "chosen": {}, "second": {}}
			rt := switchingRuntime(t, store, models, rootAgent(models[""]))
			require.NoError(t, rt.SetAgentModel(t.Context(), "root", "chosen"))

			_, events, err := rt.ContinueStream(t.Context(), sessionID, func(sess *session.Session) {
				sess.SetAgentModelOverride("root", tt.ref)
			})
			require.NoError(t, err)
			drain(events)

			for name, model := range models {
				if name == tt.ref {
					assert.Len(t, model.received(), 1)
				} else {
					assert.Empty(t, model.received(), "model %q", name)
				}
			}
		})
	}
}

func TestModelOverrideThatCannotBeAppliedWarnsAndContinues(t *testing.T) {
	t.Parallel()
	models := map[string]*transcriptProvider{"chosen": {}}
	tests := []struct {
		name      string
		overrides map[string]string
		runtime   func(t *testing.T, store session.Store, root *agent.Agent) *DurableRuntime
	}{
		{
			name:      "unknown model",
			overrides: map[string]string{"root": "gone"},
			runtime: func(t *testing.T, store session.Store, root *agent.Agent) *DurableRuntime {
				t.Helper()
				rt := switchingRuntime(t, store, models, root)
				// What an earlier stretch of the run left is not the configured model.
				require.NoError(t, rt.SetAgentModel(t.Context(), "root", "chosen"))
				return rt
			},
		},
		{
			name:      "missing agent",
			overrides: map[string]string{"gone": "chosen"},
			runtime: func(t *testing.T, store session.Store, root *agent.Agent) *DurableRuntime {
				t.Helper()
				return switchingRuntime(t, store, models, root)
			},
		},
		{
			name:      "runtime without model switching",
			overrides: map[string]string{"root": "chosen"},
			runtime: func(t *testing.T, store session.Store, root *agent.Agent) *DurableRuntime {
				t.Helper()
				return durableRuntime(t, store, root)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := durableStore(t)
			sessionID := leftAt(t, store, checkpoint{Phase: phaseModel, Session: sessionState{ModelOverrides: tt.overrides}})
			configured := &transcriptProvider{}

			events := continued(t, tt.runtime(t, store, rootAgent(configured)), sessionID)

			assert.Len(t, overrideWarnings(events), 1)
			assert.Len(t, configured.received(), 1)
			assert.Empty(t, recordedRuns(t, store))
		})
	}
}

func TestModelOverrideWarningsDoNotBlockContinueStream(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	overrides := make(map[string]string)
	for i := range defaultEventChannelCapacity + 10 {
		overrides[fmt.Sprintf("gone_%d", i)] = "chosen"
	}
	sessionID := leftAt(t, store, checkpoint{Phase: phaseModel, Session: sessionState{ModelOverrides: overrides}})

	// continued reads the stream only once ContinueStream has returned.
	events := continued(t, durableRuntime(t, store, rootAgent(&transcriptProvider{})), sessionID)

	assert.Len(t, overrideWarnings(events), len(overrides))
}

func TestDiscardRunDropsAnUnfinishedModelSwitch(t *testing.T) {
	t.Parallel()
	store := durableStore(t)
	sessionID := leftAt(t, store, checkpoint{Phase: phaseModel, Session: sessionState{ModelOverrides: map[string]string{}}})
	setStoredOverrides(t, store, sessionID, map[string]string{"root": "chosen"})

	require.NoError(t, durableRuntime(t, store, rootAgent(&transcriptProvider{})).DiscardRun(t.Context(), sessionID))

	assert.Empty(t, storedOverrides(t, store, sessionID))
}

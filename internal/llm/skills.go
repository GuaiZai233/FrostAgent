package llm

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/agent"
	"github.com/GuaiZai233/FrostAgent/internal/skills"
)

// SkillPolicy receives only the trusted input and session capability for a turn.
type SkillPolicy interface {
	Activate(context.Context, skills.Turn, string) error
	Prompt(context.Context, skills.Turn) (string, error)
}

func (e *Engine) skillPolicy() SkillPolicy {
	if e.SkillPolicy != nil {
		return e.SkillPolicy
	}
	if e.Skills != nil { // Direct Engine constructors use the same policy.
		return &skills.Module{Store: e.Skills}
	}
	return nil
}

type activeSkill = skills.Activation

func (s *SessionContext) ActivateSkill(name, revision, arguments string, epoch uint64) error {
	return s.ApplySkill(name, activeSkill{Revision: revision, Arguments: arguments}, epoch, nil)
}

// ApplySkill removes only unchanged entries from an invalid snapshot before
// checking capacity. Epoch validation protects both cleanup and activation.
// Callers providing invalid entries must hold the matching Store snapshot guard.
func (s *SessionContext) ApplySkill(name string, activation activeSkill, epoch uint64, invalid map[string]activeSkill) error {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	if epoch != 0 && s.epoch != epoch {
		return fmt.Errorf("会话已重置，技能调用已失效")
	}
	if s.activeSkills == nil {
		s.activeSkills = map[string]activeSkill{}
	}
	for name, observed := range invalid {
		if current, exists := s.activeSkills[name]; exists && current == observed {
			delete(s.activeSkills, name)
		}
	}
	if _, exists := s.activeSkills[name]; !exists && len(s.activeSkills) >= skills.MaxActive {
		return fmt.Errorf("当前会话最多加载 %d 个技能，请重置会话后再试", skills.MaxActive)
	}
	s.activeSkills[name] = activation
	return nil
}

func (s *SessionContext) HasActiveSkill(name, revision string) bool {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	active, ok := s.activeSkills[name]
	return ok && active.Revision == revision
}

func (s *SessionContext) skillSnapshot() map[string]activeSkill {
	active, _ := s.SkillSnapshot()
	return active
}

func (s *SessionContext) SkillSnapshot() (map[string]activeSkill, uint64) {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	result := map[string]activeSkill{}
	maps.Copy(result, s.activeSkills)
	return result, s.epoch
}

// ForgetSkills atomically checks the entire snapshot, even when nothing is
// obsolete: a concurrent activation must be included in the next prompt.
func (s *SessionContext) ForgetSkills(epoch, observedEpoch uint64, observed map[string]activeSkill, invalid []string) (bool, error) {
	s.mu.Lock()
	defer s.unlockCheckpoint()
	if epoch != 0 && s.epoch != epoch {
		return false, fmt.Errorf("会话已重置，技能调用已失效")
	}
	if s.epoch != observedEpoch || !maps.Equal(s.activeSkills, observed) {
		return false, nil
	}
	for _, name := range invalid {
		delete(s.activeSkills, name)
	}
	return true, nil
}

func (e *Engine) skillTurn(ctx context.Context) skills.Turn {
	run, _ := RunContextFromContext(ctx)
	return skills.Turn{Epoch: run.Epoch, Session: func() skills.Session {
		if session := e.skillSession(ctx); session != nil {
			return session
		}
		return nil
	}}
}

func (e *Engine) skillSession(ctx context.Context) *SessionContext {
	run, ok := RunContextFromContext(ctx)
	if run.SkillState != nil {
		return run.SkillState
	}
	// A temporary conversation without its own turn must not fall back to
	// the shared session's skill activations.
	if !ok || run.TempChat != nil {
		return nil
	}
	return e.promptTraceSession(ctx)
}

// Prompt inspection belongs to the administrator's conversation diagnostic,
// not to public history or another sender's execution context.
func (e *Engine) promptTraceSession(ctx context.Context) *SessionContext {
	run, ok := RunContextFromContext(ctx)
	if !ok || run.SessionID == "" || e.SessionManager == nil {
		return nil
	}
	session, ok := e.SessionManager.Get(run.SessionID)
	if !ok {
		return nil
	}
	sess, _ := session.(*SessionContext)
	return sess
}

func skillInput(run RunContext, messages []ChatMessage) (string, bool) {
	if run.TempChat != nil || (run.Turn != nil && run.Turn.completion) {
		// Neither a temporary chat nor a synthetic completion is a durable
		// dialogue input. In particular, never drain its lane's slash inputs.
		return "", false
	}
	prompt := run.MemorySource.Content
	if prompt == "" && run.ActorUserID == "" {
		prompt = extractLastUserMessage(messages)
	}
	return prompt, true
}

// A superseded input may never reach activateRequestedSkill. Retain only the
// input on its original lane. The successor must pass access checks before
// it can activate anything, using the current skill policy.
func (e *Engine) retainInterruptedSkillInput(run RunContext, messages []ChatMessage) {
	if !run.Turn.Interrupted() || run.Turn.lane == nil || e.skillPolicy() == nil {
		return
	}
	prompt, ok := skillInput(run, messages)
	if !ok {
		return
	}
	lane := run.Turn.lane
	lane.mu.Lock()
	defer lane.mu.Unlock()
	if lane.active == run.Turn && !lane.proactive {
		lane.skillInputs = append(lane.skillInputs, prompt)
	}
}

func (e *Engine) activateRequestedSkill(ctx context.Context, messages []ChatMessage) error {
	policy := e.skillPolicy()
	if policy == nil {
		return nil
	}
	run, _ := RunContextFromContext(ctx)
	prompt, ok := skillInput(run, messages)
	if !ok {
		return nil
	}
	turn := e.skillTurn(ctx)
	turn.CheckAccess = func() error {
		if stop := e.validateAccess(ctx, run); stop.Decision != agent.Continue {
			return &deniedIteration{stop}
		}
		return nil
	}
	if run.Turn != nil && run.Turn.lane != nil {
		lane := run.Turn.lane
		lane.mu.Lock()
		lane.skillInputs = append(lane.skillInputs, prompt)
		inputs := append([]string(nil), lane.skillInputs...)
		lane.mu.Unlock()
		for _, input := range inputs {
			if err := policy.Activate(ctx, turn, input); err != nil {
				return err
			}
			lane.mu.Lock()
			lane.skillInputs = lane.skillInputs[1:]
			lane.mu.Unlock()
		}
		return nil
	}
	return policy.Activate(ctx, turn, prompt)
}

const skillsContextPrefix = skills.ContextPrefix

func (e *Engine) skillMessages(ctx context.Context, messages []ChatMessage) ([]ChatMessage, error) {
	policy := e.skillPolicy()
	if policy == nil {
		return messages, nil
	}
	prompt, err := policy.Prompt(ctx, e.skillTurn(ctx))
	if err != nil {
		return nil, err
	}
	result := make([]ChatMessage, 0, len(messages)+1)
	for _, message := range messages {
		content, _ := message.Content.(string)
		if message.Role == "system" && strings.HasPrefix(content, skillsContextPrefix) {
			continue
		}
		result = append(result, message)
	}
	// Place skill instructions after the primary system message, before conversation history.
	position := 0
	if len(result) > 0 && result[0].Role == "system" {
		position = 1
	}
	result = append(result, ChatMessage{})
	copy(result[position+1:], result[position:])
	result[position] = ChatMessage{Role: "system", Content: prompt}
	return result, nil
}

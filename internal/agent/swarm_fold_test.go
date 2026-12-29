package agent

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taigrr/crush/internal/message"
)

// SW-4: a queue-mode swarm message arriving mid-turn must wait for the
// turn to end (its own turn), while a btw swarm aside is folded.
func TestDrainQueueForStep_QueueModeSwarmNotFolded(t *testing.T) {
	t.Parallel()

	env := testEnv(t)
	a := NewSessionAgent(SessionAgentOptions{
		Sessions: env.sessions,
		Messages: env.messages,
	}).(*sessionAgent)

	const sessionID = "swarm-fold"
	a.messageQueue.Set(sessionID, []SessionAgentCall{
		{SessionID: sessionID, Prompt: "queue", acceptSeq: 1, SwarmParts: []message.SwarmMessage{{Text: "queue"}}},
		{SessionID: sessionID, Prompt: "btw", acceptSeq: 2, SwarmParts: []message.SwarmMessage{{Text: "btw", BTW: true}}},
	})

	fold, _ := a.drainQueueForStep(sessionID, "")
	require.Len(t, fold, 1)
	require.Equal(t, "btw", fold[0].Prompt)

	kept, _ := a.messageQueue.Get(sessionID)
	require.Len(t, kept, 1)
	require.Equal(t, "queue", kept[0].Prompt)
}

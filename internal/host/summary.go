package host

import (
	"encoding/json"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/model"
)

const summaryRequest = "This conversation is about to be shortened. Write a summary that lets you go on without the earlier messages. Do not call tools. " +
	"Include: what is done and what is left; decisions, and the reasons for them; facts, names, paths, IDs and revisions you still need, exactly as written; " +
	"what others are doing for you or waiting for. The task itself and messages you have not answered will be kept, so do not repeat them."

// tokensOf guesses a size at 4 bytes a token, and a fixed number for an image.
func tokensOf(v any) (n int64) {
	b, _ := json.Marshal(v)
	if m, ok := v.(model.Message); ok {
		v = []model.Message{m}
	}
	if ms, ok := v.([]model.Message); ok {
		for _, m := range ms {
			for _, r := range m.ToolResults {
				n += model.ImageTokens * int64(len(r.Images))
			}
		}
	}
	return n + int64(len(b))/4
}

func lastReply(history []model.Message) int {
	i := len(history) - 1
	for i >= 0 && history[i].Role != "assistant" {
		i--
	}
	return i
}

func shortened(history []model.Message) bool { return len(history) > 0 && history[0].Summary }

type decision int

const (
	normally decision = iota
	summarize
	giveUp // the conversation does not fit, and a summary would not change that
)

// plan decides about the next call of a conversation. The size of the last one
// is used if the provider reported it. The rest is a guess.
func (t *talk) plan(last int64, history, add []model.Message, force bool) (decision, int64) {
	a := t.a
	size := tokensOf(add)
	replied := lastReply(history)
	if last > 0 && replied >= 0 {
		size += last + tokensOf(history[replied+1:])
	} else {
		size += tokensOf(t.opening) + tokensOf(toolList(t.allowed)) + tokensOf(firstMessage(t.Conversation)) + tokensOf(history)
	}
	window := a.Endpoint.Window(a.Role.Model.Name)
	over := window > 0 && size >= threshold(a.Assignment, window)
	switch {
	case replied >= 0 && (over || force):
		return summarize, size
	case over && shortened(history), window > 0 && size >= window:
		return giveUp, size
	}
	return normally, size
}

func threshold(a control.Assignment, window int64) int64 {
	return int64(a.Role.Context.CompactAt * float64(window))
}

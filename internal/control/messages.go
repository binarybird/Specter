package control

import (
	"encoding/json"
	"fmt"
)

type body struct {
	Text string          `json:"text,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
}

// incoming is a message as its recipient reads it.
type incoming struct {
	number          int64
	from, kind, typ string
	body            body
}

func (m incoming) String() string {
	text := m.body.Text
	if m.body.Data != nil {
		text += "\n\nData:\n" + string(m.body.Data)
	}
	if m.kind == "notice" {
		return "Notice from Specter:\n" + text
	}
	return fmt.Sprintf("Message m%d from %s (%s):\n%s", m.number, m.from, m.kind, text)
}

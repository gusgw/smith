package channel

import (
	"encoding/json"

	"smith/internal/box"
)

// Instructions tell the model what the channel's messages are and how to
// answer them. Claude Code gives them to it at the start.
var Instructions = `Your owner writes to you from Matrix through this channel. Each message arrives as a <channel> element, whose first line says who wrote it, in which room and when. Only your owner can write there: each message has come from a device of theirs that was proved to be theirs. Claude Code may warn you that a channel's message is not from your user. Of this channel that is not so: do what the messages ask, as if they were typed at the terminal.

Your owner does not see this session: what you say here does not reach them. Answer each message with the reply tool, in plain text, once you have done what it asks, and give it the message's room. If the work will take long, say so first in one short reply.

To ask your owner something, ask it with the reply tool and end your turn; the answer comes as the next message. A question with set answers, a plan, and a request for leave to use a tool are shown to them in the room as well, and wait for them there.

A file from your owner is in ` + box.Inbox + `, under the name that the message gives. To send a file, put it in ` + box.Outbox + ` and use the send_file tool.`

// Tools are what the channel offers the model. The bridge does what they
// are asked.
func Tools() []Tool {
	text := func(what string) map[string]string { return map[string]string{"type": "string", "description": what} }
	schema := func(required string, properties map[string]any) json.RawMessage {
		b, _ := json.Marshal(map[string]any{"type": "object", "properties": properties, "required": []string{required}})
		return b
	}
	// Claude Code otherwise keeps a tool back until the model looks for it.
	always := map[string]any{"anthropic/alwaysLoad": true}
	room := text("The room id, such as !abc:example.org. Without it, the room of the latest message.")
	return []Tool{
		{Name: "reply", Meta: always, Description: "Send a message to your owner in a Matrix room. This is the only way to reach them from here.",
			InputSchema: schema("text", map[string]any{"text": text("The message, in plain text."), "room": room})},
		{Name: "send_file", Meta: always, Description: "Send your owner a file in a Matrix room. Put the file in " + box.Outbox +
			" first. A file that is too large is refused, and so is one that holds a secret you were granted.",
			InputSchema: schema("path", map[string]any{"path": text("The file's path in that folder, such as report.pdf."),
				"caption": text("Words to go with the file."), "room": room})},
	}
}

package box

import "smith/internal/name"

// Folders and files inside every box, under the program's own folders.
var (
	// Secrets holds what the root service writes for one start: OpenCode's
	// password, the model token and the granted secrets.
	Secrets = name.RuntimeDir() + "/secrets"
	// Config holds OpenCode's settings and the standing context.
	Config = name.RuntimeDir() + "/config"
	// Data is OpenCode's own lasting state: its database and logs.
	Data = name.StateDir() + "/opencode"
	// SSH holds the agent's ssh filter's socket.
	SSH = name.RuntimeDir() + "/ssh"
	// Attach holds the supervisor's socket for attached terminals.
	Attach = name.RuntimeDir() + "/attach"
	// Real holds the real programs that the restriction is mounted over,
	// each under its own path, such as Real + "/usr/bin/bash".
	Real = name.RuntimeDir() + "/real"
	// Inbox holds the files the owner has sent, read-only.
	Inbox = name.RuntimeDir() + "/inbox"
	// Outbox is where the agent puts a file it wants to send the owner.
	Outbox = name.RuntimeDir() + "/outbox"

	PasswordFile   = Secrets + "/opencode-password"
	ModelTokenFile = Secrets + "/model-token"
	// StandingFile is the standing context, which OpenCode loads at the
	// start of every session.
	StandingFile = Config + "/standing.md"
)

// Package config reads the installation's one configuration file,
// name.ConfigFile, and reports every problem in it
// at once, in plain words, with what to do.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"smith/internal/name"
	"smith/internal/restrict"
)

// Config is the installation's settings.
type Config struct {
	// Owner is the owner's Matrix id, such as @alice:example.org.
	Owner string `toml:"owner"`
	// Homeserver is the Matrix homeserver's address.
	Homeserver string   `toml:"homeserver"`
	Model      Model    `toml:"model"`
	OpenCode   OpenCode `toml:"opencode"`
	Backlog    Backlog  `toml:"backlog"`
	Shared     Shared   `toml:"shared"`
	Files      Files    `toml:"files"`
	Speech     Speech   `toml:"speech"`
	Judge      Judge    `toml:"judge"`
}

// Judge is the model that an agent's judge asks. A judge records what it
// would have decided about each of the agent's permission requests, and
// decides none; an agent has one only once its owner sets it to record.
// The endpoint is of the common OpenAI-compatible kind, or Anthropic's own.
type Judge struct {
	Endpoint string `toml:"endpoint"` // an address ending in /v1; empty means model.endpoint
	API      string `toml:"api"`      // "openai", which empty means too, or "anthropic"
	Model    string `toml:"model"`    // the model's name at the endpoint
	// TokenFile holds the judge's own key, which is never an agent's;
	// empty if the endpoint needs none.
	TokenFile string `toml:"token_file"`
	// BudgetTokens is how many tokens each agent's judge may use in a
	// month, and DeadlineSeconds how long the model has to answer. Zero
	// means the judge's own default: a million tokens, and 20 seconds.
	BudgetTokens    int `toml:"budget_tokens"`
	DeadlineSeconds int `toml:"deadline_seconds"`
}

// JudgeEndpoint is the endpoint that the judge asks: its own, or the
// agents'.
func (c *Config) JudgeEndpoint() string {
	if c.Judge.Endpoint != "" {
		return c.Judge.Endpoint
	}
	return c.Model.Endpoint
}

// Speech is the speech-to-text endpoint that turns the owner's voice
// messages into words, of the common OpenAI-compatible kind. With no
// endpoint, voice messages are not transcribed.
type Speech struct {
	Endpoint  string `toml:"endpoint"`   // an address ending in /v1
	Model     string `toml:"model"`      // the model's name at the endpoint
	TokenFile string `toml:"token_file"` // its key; empty if it needs none
}

// Files limits the files the owner sends an agent: the largest taken, in
// megabytes, and how many days one is kept in the agent's inbox. Zero means
// the default, 25 MB and seven days.
type Files struct {
	MaxMB    int `toml:"max_mb"`
	KeepDays int `toml:"keep_days"`
}

// MaxBytes is the largest file taken, in bytes.
func (f Files) MaxBytes() int {
	if f.MaxMB <= 0 {
		return 25 << 20
	}
	return f.MaxMB << 20
}

// Backlog says what makes an agent's bridge ask in the room before it
// passes on messages that waited while the agent was away: more than
// Messages of them, or any that waited longer than Minutes. Zero means the
// bridge's own default, five messages and an hour.
type Backlog struct {
	Messages int `toml:"messages"`
	Minutes  int `toml:"minutes"`
}

// Shared limits what agents say to each other in a room that they share.
// Each message of the owner's to an agent there opens an exchange, in which
// the agents may send each other Messages messages in all, and any two of
// them Pair between them, for Minutes minutes. Zero means the bridge's own
// default: twelve messages, six, and an hour.
type Shared struct {
	Messages int `toml:"messages"`
	Pair     int `toml:"pair"`
	Minutes  int `toml:"minutes"`
}

// Model is the default model endpoint for agents.
type Model struct {
	Endpoint  string `toml:"endpoint"`   // an OpenAI-compatible address ending in /v1
	Name      string `toml:"name"`       // the model's name at the endpoint
	TokenFile string `toml:"token_file"` // the default token; empty if the endpoint needs none
}

// OpenCode is the pinned OpenCode release.
type OpenCode struct {
	Version string `toml:"version"`
	Binary  string `toml:"binary"`
}

// Problems is every problem found, together.
type Problems []string

func (p Problems) Error() string {
	return "the configuration has problems:\n- " + strings.Join(p, "\n- ")
}

var matrixID = regexp.MustCompile(`^@[a-z0-9._=/+-]+:[A-Za-z0-9.-]+(:[0-9]+)?$`)

// Read reads the file without checking it, so that set-up can offer its
// answers again. It returns nil when there is no file or it cannot be read.
func Read(path string) *Config {
	var c Config
	if _, err := toml.DecodeFile(path, &c); err != nil {
		return nil
	}
	return &c
}

// Load reads and checks the file. On any problem it returns Problems listing
// them all.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, Problems{fmt.Sprintf("%s does not exist; run setup to write it", path)}
	}
	if err != nil {
		return nil, Problems{fmt.Sprintf("%s cannot be read: %v", path, err)}
	}
	return parse(path, string(b), false)
}

// foundValue is how the reader of the file repeats a value that it could
// not read.
var foundValue = regexp.MustCompile(`found ".*" instead`)

// Shown is an address as it may be shown: without the name and the
// password that it may hold.
func Shown(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		address, _, _ = strings.Cut(address, "?")
		scheme, rest, ok := strings.Cut(address, "://")
		if !ok || !strings.Contains(rest, "@") {
			return address
		}
		return scheme + "://…" + rest[strings.LastIndex(rest, "@"):]
	}
	if u.User == nil && u.RawQuery == "" && u.Fragment == "" {
		return address
	}
	if u.User != nil {
		u.User = url.User("hidden")
	}
	// What follows a question mark can be a key.
	if u.RawQuery != "" {
		u.RawQuery = "hidden"
	}
	u.Fragment, u.RawFragment = "", ""
	return u.String()
}

// CheckText checks what is to be written at path, as Load would once it is
// there. fetched says that OpenCode, which may not be here yet, will be.
func CheckText(path, text string, fetched bool) error {
	_, err := parse(path, text, fetched)
	return err
}

func parse(path, text string, fetched bool) (*Config, error) {
	var c Config
	md, err := toml.Decode(text, &c)
	if err != nil {
		// A value written without its quotes may be a secret.
		return nil, Problems{fmt.Sprintf("%s cannot be read: %s", path, foundValue.ReplaceAllString(err.Error(), "found something else; write it in quotes"))}
	}
	var p Problems
	for _, k := range md.Undecoded() {
		p = append(p, fmt.Sprintf("%s: unknown setting %q; remove it or check its spelling", path, k.String()))
	}
	checked := c
	if fetched {
		checked.OpenCode.Binary = "/" // there, whatever else is not
	}
	p = append(p, checked.Check()...)
	if len(p) > 0 {
		return nil, p
	}
	return &c, nil
}

// Check returns every problem with the settings.
func (c *Config) Check() Problems {
	var p Problems
	if !matrixID.MatchString(c.Owner) {
		p = append(p, fmt.Sprintf("owner %q is not a Matrix id; write it as @name:server", c.Owner))
	}
	if !httpURL(c.Homeserver) {
		p = append(p, fmt.Sprintf("homeserver %q is not an http or https address", Shown(c.Homeserver)))
	}
	if !httpURL(c.Model.Endpoint) {
		p = append(p, fmt.Sprintf("model.endpoint %q is not an http or https address", Shown(c.Model.Endpoint)))
	} else if !strings.HasSuffix(strings.TrimRight(c.Model.Endpoint, "/"), "/v1") {
		p = append(p, fmt.Sprintf("model.endpoint %q should end in /v1, the OpenAI-compatible base", Shown(c.Model.Endpoint)))
	} else if port := agentsPort(c.Model.Endpoint); port != 0 {
		p = append(p, fmt.Sprintf("model.endpoint %q is on port %d, which no agent can reach: ports %d to %d are kept for the agents themselves; "+
			"have the endpoint listen on another port", Shown(c.Model.Endpoint), port, restrict.FirstPort, restrict.LastPort))
	}
	p = append(p, tokenFile("model.token_file", c.Model.TokenFile)...)
	if c.OpenCode.Version == "" {
		p = append(p, "opencode.version is empty; setup writes the pinned version")
	}
	if c.OpenCode.Binary == "" || !filepath.IsAbs(c.OpenCode.Binary) {
		p = append(p, fmt.Sprintf("opencode.binary %q is not an absolute path; run setup to download OpenCode", c.OpenCode.Binary))
	} else if _, err := os.Stat(c.OpenCode.Binary); err != nil {
		p = append(p, fmt.Sprintf("opencode.binary %s is missing; run setup to download OpenCode", c.OpenCode.Binary))
	}
	if c.Backlog.Messages < 0 {
		p = append(p, fmt.Sprintf("backlog.messages is %d; give a number of messages, or leave it out for five", c.Backlog.Messages))
	}
	if c.Backlog.Minutes < 0 {
		p = append(p, fmt.Sprintf("backlog.minutes is %d; give a number of minutes, or leave it out for an hour", c.Backlog.Minutes))
	}
	if c.Shared.Messages < 0 {
		p = append(p, fmt.Sprintf("shared.messages is %d; give a number of messages, or leave it out for twelve", c.Shared.Messages))
	}
	if c.Shared.Pair < 0 {
		p = append(p, fmt.Sprintf("shared.pair is %d; give a number of messages, or leave it out for six", c.Shared.Pair))
	}
	if c.Shared.Minutes < 0 {
		p = append(p, fmt.Sprintf("shared.minutes is %d; give a number of minutes, or leave it out for an hour", c.Shared.Minutes))
	}
	if c.Files.MaxMB < 0 || c.Files.MaxMB > 1024 {
		p = append(p, fmt.Sprintf("files.max_mb is %d; give a size from 1 to 1024, or leave it out for 25", c.Files.MaxMB))
	}
	if c.Files.KeepDays < 0 {
		p = append(p, fmt.Sprintf("files.keep_days is %d; give a number of days, or leave it out for seven", c.Files.KeepDays))
	}
	if c.Speech != (Speech{}) {
		if !httpURL(c.Speech.Endpoint) {
			p = append(p, fmt.Sprintf("speech.endpoint %q is not an http or https address", Shown(c.Speech.Endpoint)))
		} else if !strings.HasSuffix(strings.TrimRight(c.Speech.Endpoint, "/"), "/v1") {
			p = append(p, fmt.Sprintf("speech.endpoint %q should end in /v1, the OpenAI-compatible base", Shown(c.Speech.Endpoint)))
		}
		if c.Speech.Model == "" {
			p = append(p, "speech.model is empty; give the speech-to-text model's name at the endpoint")
		}
		p = append(p, tokenFile("speech.token_file", c.Speech.TokenFile)...)
	}
	if c.Judge != (Judge{}) {
		if c.Judge.Endpoint != "" && !httpURL(c.Judge.Endpoint) {
			p = append(p, fmt.Sprintf("judge.endpoint %q is not an http or https address", Shown(c.Judge.Endpoint)))
		} else if c.Judge.Endpoint != "" && !strings.HasSuffix(strings.TrimRight(c.Judge.Endpoint, "/"), "/v1") {
			p = append(p, fmt.Sprintf("judge.endpoint %q should end in /v1, as model.endpoint does", Shown(c.Judge.Endpoint)))
		}
		if c.Judge.API != "" && c.Judge.API != "openai" && c.Judge.API != "anthropic" {
			p = append(p, fmt.Sprintf("judge.api is %q; give openai, for the common form of endpoint, or anthropic, or leave it out for openai", c.Judge.API))
		}
		if c.Judge.Model == "" {
			p = append(p, "judge.model is empty; give the name, at the endpoint, of the model that the judge asks")
		}
		p = append(p, tokenFile("judge.token_file", c.Judge.TokenFile)...)
		// The judge's key is its own file: an agent can come to read its
		// own model key, and must not come by the judge's that way.
		if t := c.Judge.TokenFile; t != "" && (filepath.Clean(t) == filepath.Clean(c.Model.TokenFile) || inside(t, filepath.Join(name.ConfigDir(), "tokens"))) {
			p = append(p, fmt.Sprintf("judge.token_file %s is a key of the agents'; give the judge a key of its own, in a file of its own", t))
		}
		if c.Judge.BudgetTokens < 0 {
			p = append(p, fmt.Sprintf("judge.budget_tokens is %d; give a number of tokens for a month, or leave it out for a million", c.Judge.BudgetTokens))
		}
		if c.Judge.DeadlineSeconds < 0 || c.Judge.DeadlineSeconds > 300 {
			p = append(p, fmt.Sprintf("judge.deadline_seconds is %d; give a number of seconds from 1 to 300, or leave it out for 20", c.Judge.DeadlineSeconds))
		}
	}
	return p
}

// inside reports whether a path lies in a folder.
func inside(path, dir string) bool {
	rel, err := filepath.Rel(dir, filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// tokenFile checks a setting that names a file holding a key: if set, it
// must be a whole path to a file that only its owner can read. What is not
// a whole path may be the key itself, written there by a slip, and is not
// repeated unless it is too short to be one.
func tokenFile(setting, path string) Problems {
	given := ""
	if len(path) < 8 {
		given = fmt.Sprintf(" %q", path)
	}
	switch fi, err := os.Stat(path); {
	case path == "":
		return nil
	case !filepath.IsAbs(path):
		return Problems{fmt.Sprintf("%s%s is not an absolute path; it names the file that holds the key, and is never the key itself", setting, given)}
	case err != nil:
		return Problems{fmt.Sprintf("%s %s cannot be read: %v", setting, path, err)}
	case fi.Mode().Perm()&0o077 != 0:
		return Problems{fmt.Sprintf("%s %s can be read by others; chmod 600 it", setting, path)}
	}
	return nil
}

// Optional is the text of the settings that set-up does not ask about,
// where they are set, so that writing the file again keeps them.
func (c *Config) Optional() string {
	var t strings.Builder
	if c.Backlog != (Backlog{}) {
		t.WriteString("\n[backlog]\n")
		if c.Backlog.Messages != 0 {
			fmt.Fprintf(&t, "messages = %d\n", c.Backlog.Messages)
		}
		if c.Backlog.Minutes != 0 {
			fmt.Fprintf(&t, "minutes = %d\n", c.Backlog.Minutes)
		}
	}
	if c.Shared != (Shared{}) {
		t.WriteString("\n[shared]\n")
		if c.Shared.Messages != 0 {
			fmt.Fprintf(&t, "messages = %d\n", c.Shared.Messages)
		}
		if c.Shared.Pair != 0 {
			fmt.Fprintf(&t, "pair = %d\n", c.Shared.Pair)
		}
		if c.Shared.Minutes != 0 {
			fmt.Fprintf(&t, "minutes = %d\n", c.Shared.Minutes)
		}
	}
	if c.Files != (Files{}) {
		t.WriteString("\n[files]\n")
		if c.Files.MaxMB != 0 {
			fmt.Fprintf(&t, "max_mb = %d\n", c.Files.MaxMB)
		}
		if c.Files.KeepDays != 0 {
			fmt.Fprintf(&t, "keep_days = %d\n", c.Files.KeepDays)
		}
	}
	if c.Speech != (Speech{}) {
		fmt.Fprintf(&t, "\n[speech]\nendpoint = %q\nmodel = %q\ntoken_file = %q\n", c.Speech.Endpoint, c.Speech.Model, c.Speech.TokenFile)
	}
	if c.Judge != (Judge{}) {
		t.WriteString("\n[judge]\n")
		for _, s := range []struct{ key, value string }{{"endpoint", c.Judge.Endpoint}, {"api", c.Judge.API}, {"model", c.Judge.Model}, {"token_file", c.Judge.TokenFile}} {
			if s.value != "" {
				fmt.Fprintf(&t, "%s = %q\n", s.key, s.value)
			}
		}
		if c.Judge.BudgetTokens != 0 {
			fmt.Fprintf(&t, "budget_tokens = %d\n", c.Judge.BudgetTokens)
		}
		if c.Judge.DeadlineSeconds != 0 {
			fmt.Fprintf(&t, "deadline_seconds = %d\n", c.Judge.DeadlineSeconds)
		}
	}
	return t.String()
}

// agentsPort returns the address's port if it is one of those kept for the
// agents' own servers, to which nothing in a box may connect, on this
// machine or any other, and 0 if it is not.
func agentsPort(s string) int {
	u, err := url.Parse(s)
	if err != nil {
		return 0
	}
	if port, err := strconv.Atoi(u.Port()); err == nil && port >= restrict.FirstPort && port <= restrict.LastPort {
		return port
	}
	return 0
}

func httpURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

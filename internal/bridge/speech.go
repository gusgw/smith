package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"time"
)

// Speech turns a recording into words through a speech-to-text endpoint of
// the common OpenAI-compatible kind: the recording is posted to
// Endpoint/audio/transcriptions with the model's name, and the words come
// back as JSON.
type Speech struct {
	Endpoint string // ending in /v1
	Model    string
	// TokenFile holds the endpoint's key, if it needs one. It is read for
	// each recording and never logged.
	TokenFile string
	HTTP      *http.Client
}

// SpeechTimeout is the longest one transcription may take. Other messages
// wait meanwhile.
var SpeechTimeout = 2 * time.Minute

// MaxSpeechBytes is the largest recording sent for transcription, which is
// the usual limit of such endpoints. It is held in memory while it is sent.
const MaxSpeechBytes = 25 << 20

// Transcribe returns the words spoken in the recording at path. name is
// the recording's name, whose ending tells the endpoint its format.
func (s *Speech) Transcribe(ctx context.Context, path, name string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, SpeechTimeout)
	defer cancel()
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.Size() > MaxSpeechBytes {
		return "", fmt.Errorf("the recording is larger than %d MB, too large to transcribe", MaxSpeechBytes>>20)
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	form.WriteField("model", s.Model)
	form.WriteField("response_format", "json")
	part, err := form.CreateFormFile("file", name)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(part, f); err != nil {
		return "", err
	}
	form.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.Endpoint, "/")+"/audio/transcriptions", &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	if s.TokenFile != "" {
		token, err := os.ReadFile(s.TokenFile)
		if err != nil {
			return "", fmt.Errorf("reading the speech endpoint's key: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	}
	client := s.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("the speech endpoint did not answer: %w", err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", fmt.Errorf("reading the speech endpoint's answer: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the speech endpoint answered %s", resp.Status)
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(answer, &out); err != nil {
		return "", fmt.Errorf("the speech endpoint's answer was not understood: %w", err)
	}
	return strings.TrimSpace(out.Text), nil
}

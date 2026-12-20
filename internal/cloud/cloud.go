// Package cloud talks to AI models that run on a provider's servers, for
// when a model is too big for this computer. Each provider needs the user's
// own API key. Messages sent to a cloud model leave the computer.
package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Provider is a cloud service Ivme can talk to.
type Provider struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Kind    string `json:"kind"` // "anthropic" (Claude API) or "openai" (OpenAI-compatible)
	BaseURL string `json:"baseUrl,omitempty"`
	KeyURL  string `json:"keyUrl,omitempty"` // where the user gets a key
	Free    bool   `json:"free"`             // has a free tier
	Custom  bool   `json:"custom,omitempty"` // the user gives the address
}

// Providers are offered in this order.
var Providers = []Provider{
	{ID: "anthropic", Name: "Claude (Anthropic)", Kind: "anthropic", KeyURL: "https://console.anthropic.com/settings/keys"},
	{ID: "gemini", Name: "Google Gemini", Kind: "openai", BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", KeyURL: "https://aistudio.google.com/apikey", Free: true},
	{ID: "openai", Name: "OpenAI", Kind: "openai", BaseURL: "https://api.openai.com/v1", KeyURL: "https://platform.openai.com/api-keys"},
	{ID: "openrouter", Name: "OpenRouter", Kind: "openai", BaseURL: "https://openrouter.ai/api/v1", KeyURL: "https://openrouter.ai/keys", Free: true},
	{ID: "groq", Name: "Groq", Kind: "openai", BaseURL: "https://api.groq.com/openai/v1", KeyURL: "https://console.groq.com/keys", Free: true},
	{ID: "huggingface", Name: "Hugging Face", Kind: "openai", BaseURL: "https://router.huggingface.co/v1", KeyURL: "https://huggingface.co/settings/tokens", Free: true},
	{ID: "custom", Name: "OpenAI-compatible server", Kind: "openai", Custom: true},
}

// Find returns the provider with this id.
func Find(id string) (Provider, bool) {
	for _, p := range Providers {
		if p.ID == id {
			return p, true
		}
	}
	return Provider{}, false
}

// Model is a model a provider offers.
type Model struct {
	ID     string `json:"id"`
	Name   string `json:"name,omitempty"`
	Vision bool   `json:"vision,omitempty"`
	PDF    bool   `json:"pdf,omitempty"`
}

// Account is what is needed to call a provider.
type Account struct {
	Provider Provider
	Key      string
	BaseURL  string // overrides Provider.BaseURL (custom servers)
}

func (a Account) base() string {
	b := a.Provider.BaseURL
	if a.BaseURL != "" {
		b = a.BaseURL
	}
	return strings.TrimRight(b, "/")
}

// Client calls cloud providers.
type Client struct {
	HTTP *http.Client
}

// New returns a client that follows the system proxy and allows long answers.
func New() *Client {
	return &Client{HTTP: &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		TLSHandshakeTimeout:   20 * time.Second,
		ResponseHeaderTimeout: 3 * time.Minute,
		IdleConnTimeout:       90 * time.Second,
	}}}
}

// Error is a provider's refusal, with a hint for the most common causes.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string {
	switch e.Status {
	case 401, 403:
		return "the API key was not accepted (" + e.Message + ")"
	case 402:
		return "the account has no credit left (" + e.Message + ")"
	case 429:
		return "too many requests or the free limit is used up; try again later (" + e.Message + ")"
	}
	if Busy(e.Status) {
		return "the provider is busy right now; try again in a minute or pick another model (" + e.Message + ")"
	}
	if e.Message == "" {
		return fmt.Sprintf("the provider answered %d", e.Status)
	}
	return e.Message
}

// providerError reads an error body in the common shapes.
// Busy reports a status that means "try again shortly".
func Busy(status int) bool {
	return status == 500 || status == 502 || status == 503 || status == 504 || status == 529
}

// RetryDelay is the first wait before asking a busy provider again.
var RetryDelay = 1500 * time.Millisecond

func providerError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	// Gemini wraps its error in a list: [{"error": {...}}].
	if t := bytes.TrimSpace(b); len(t) > 0 && t[0] == '[' {
		var list []json.RawMessage
		if json.Unmarshal(t, &list) == nil && len(list) > 0 {
			b = list[0]
		}
	}
	var j struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	msg := ""
	if json.Unmarshal(b, &j) == nil {
		var obj struct{ Message string }
		var str string
		switch {
		case json.Unmarshal(j.Error, &obj) == nil && obj.Message != "":
			msg = obj.Message
		case json.Unmarshal(j.Error, &str) == nil && str != "":
			msg = str
		default:
			msg = j.Message
		}
	}
	if msg == "" {
		msg = strings.TrimSpace(string(b))
		if len(msg) > 300 {
			msg = msg[:300]
		}
	}
	if msg == "" {
		msg = resp.Status
	}
	return &Error{Status: resp.StatusCode, Message: msg}
}

// Models lists what the account can use, newest names first.
func (c *Client) Models(ctx context.Context, acc Account) ([]Model, error) {
	if acc.Key == "" && !acc.Provider.Custom {
		return nil, errors.New("add an API key first")
	}
	if acc.Provider.Kind == "anthropic" {
		return c.anthropicModels(ctx, acc)
	}
	if acc.base() == "" {
		return nil, errors.New("enter the server address first")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", acc.base()+"/models", nil)
	if err != nil {
		return nil, err
	}
	if acc.Key != "" {
		req.Header.Set("Authorization", "Bearer "+acc.Key)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, providerError(resp)
	}
	var body struct {
		Data []struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			Architecture struct {
				InputModalities []string `json:"input_modalities"`
			} `json:"architecture"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&body); err != nil {
		return nil, fmt.Errorf("unexpected model list: %w", err)
	}
	var out []Model
	for _, d := range body.Data {
		id := strings.TrimPrefix(d.ID, "models/") // Gemini
		if id == "" || !chatModel(id) {
			continue
		}
		m := Model{ID: id, Name: d.Name}
		if len(d.Architecture.InputModalities) > 0 {
			for _, x := range d.Architecture.InputModalities {
				switch x {
				case "image":
					m.Vision = true
				case "file":
					m.PDF = true
				}
			}
		} else {
			m.Vision = looksVisual(id)
		}
		out = append(out, m)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// chatModel leaves out embedding, speech and image models.
func chatModel(id string) bool {
	l := strings.ToLower(id)
	for _, s := range []string{"embed", "tts", "whisper", "dall-e", "moderation", "transcribe", "realtime", "audio", "imagen", "veo-", "-image", "aqa", "guard", "rerank"} {
		if strings.Contains(l, s) {
			return false
		}
	}
	return true
}

// looksVisual guesses image support from a model name when the provider does
// not say. A wrong guess only means the image button shows or not.
func looksVisual(id string) bool {
	l := strings.ToLower(id)
	for _, s := range []string{"vision", "-vl", "vl-", "gpt-4o", "gpt-4.1", "gpt-5", "o3", "o4", "gemini", "gemma-3", "gemma-4", "llava", "pixtral", "llama-4", "claude", "scout", "maverick"} {
		if strings.Contains(l, s) {
			return true
		}
	}
	return false
}

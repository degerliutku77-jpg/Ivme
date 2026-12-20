package cloud

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Message is one chat turn in the OpenAI format the UI speaks. Content is
// a string or a list of parts.
type Message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// Part is one piece of a message: text, an image (data URL) or a PDF.
type Part struct {
	Type     string `json:"type"` // "text", "image_url" or "file"
	Text     string `json:"text,omitempty"`
	ImageURL *struct {
		URL string `json:"url"`
	} `json:"image_url,omitempty"`
	File *struct {
		Filename string `json:"filename,omitempty"`
		FileData string `json:"file_data"` // data:application/pdf;base64,...
	} `json:"file,omitempty"`
}

// parts returns the content as parts, whatever its form.
func (m Message) parts() ([]Part, error) {
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return []Part{{Type: "text", Text: s}}, nil
	}
	var ps []Part
	if err := json.Unmarshal(m.Content, &ps); err != nil {
		return nil, fmt.Errorf("message content: %w", err)
	}
	return ps, nil
}

// dataURL splits "data:<type>;base64,<data>".
func dataURL(u string) (mediaType, data string, ok bool) {
	rest, ok := strings.CutPrefix(u, "data:")
	if !ok {
		return "", "", false
	}
	head, data, ok := strings.Cut(rest, ",")
	if !ok {
		return "", "", false
	}
	mediaType, isB64 := strings.CutSuffix(head, ";base64")
	return mediaType, data, isB64 && data != ""
}

// Writer receives the answer as OpenAI-style stream chunks, so the chat
// reads local and cloud models the same way.
type Writer struct {
	w     io.Writer
	flush func()
}

// NewWriter wraps w; flush is called after every chunk.
func NewWriter(w io.Writer, flush func()) *Writer { return &Writer{w: w, flush: flush} }

func (s *Writer) send(v any) {
	b, _ := json.Marshal(v)
	fmt.Fprintf(s.w, "data: %s\n\n", b)
	s.flush()
}

// Text sends part of the answer.
func (s *Writer) Text(t string) {
	s.send(map[string]any{"choices": []any{map[string]any{"delta": map[string]string{"content": t}}}})
}

// Reasoning sends part of the model's thinking.
func (s *Writer) Reasoning(t string) {
	s.send(map[string]any{"choices": []any{map[string]any{"delta": map[string]string{"reasoning_content": t}}}})
}

// Fail reports an error that happened after the answer started.
func (s *Writer) Fail(err error) {
	e := map[string]any{"message": err.Error()}
	var ce *Error
	if errors.As(err, &ce) {
		e["status"] = ce.Status
	}
	s.send(map[string]any{"error": e})
}

// Done ends the stream.
func (s *Writer) Done() {
	fmt.Fprint(s.w, "data: [DONE]\n\n")
	s.flush()
}

// Chat streams an answer from model. It returns an error without writing
// anything when the provider refuses at once (bad key, unknown model), so
// the caller can answer with a proper HTTP status.
// Options change how a request is made.
type Options struct {
	// Short asks for a few words (a chat title): a small output limit and,
	// where the model allows it, little thinking.
	Short bool
}

func (c *Client) Chat(ctx context.Context, acc Account, model string, msgs []Message, out *Writer, opt Options) error {
	if len(msgs) == 0 {
		return errors.New("no messages")
	}
	if acc.Provider.Kind == "anthropic" {
		return c.anthropicChat(ctx, acc, model, msgs, out, opt)
	}
	return c.openaiChat(ctx, acc, model, msgs, out, opt)
}

func (c *Client) openaiChat(ctx context.Context, acc Account, model string, msgs []Message, out *Writer, opt Options) error {
	if acc.base() == "" {
		return errors.New("enter the server address first")
	}
	req0 := map[string]any{"model": model, "messages": msgs, "stream": true}
	if opt.Short {
		req0["max_tokens"] = 1024 // room for models that think first
	}
	body, _ := json.Marshal(req0)
	var resp *http.Response
	// A busy provider ("high demand", overloaded) often answers a moment
	// later: try again twice before giving up.
	for try := 0; ; try++ {
		req, err := http.NewRequestWithContext(ctx, "POST", acc.base()+"/chat/completions", bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		if acc.Key != "" {
			req.Header.Set("Authorization", "Bearer "+acc.Key)
		}
		resp, err = c.HTTP.Do(req)
		if err != nil {
			return err
		}
		if resp.StatusCode == 200 {
			break
		}
		perr := providerError(resp)
		resp.Body.Close()
		if !Busy(resp.StatusCode) || try >= 2 {
			return perr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(RetryDelay * time.Duration(1+try*2)):
		}
	}
	defer resp.Body.Close()
	// Pass the stream through, renaming "reasoning" (OpenRouter, Groq)
	// to the "reasoning_content" the chat reads.
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		line := sc.Text()
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			break
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					Reasoning        string `json:"reasoning"`
					ReasoningContent string `json:"reasoning_content"`
				} `json:"delta"`
			} `json:"choices"`
			Error *struct {
				Message string `json:"message"`
				Code    int    `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		if chunk.Error != nil {
			out.Fail(&Error{Status: chunk.Error.Code, Message: chunk.Error.Message})
			out.Done()
			return nil
		}
		for _, ch := range chunk.Choices {
			if r := ch.Delta.ReasoningContent + ch.Delta.Reasoning; r != "" {
				out.Reasoning(r)
			}
			if ch.Delta.Content != "" {
				out.Text(ch.Delta.Content)
			}
		}
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		out.Fail(err)
	}
	out.Done()
	return nil
}

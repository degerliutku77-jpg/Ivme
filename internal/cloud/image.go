package cloud

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// ImageRequest describes a picture to make.
type ImageRequest struct {
	Prompt string
	Aspect string // "1:1", "3:2", "2:3", "16:9" or "9:16"
	Source string // optional data URL of a picture to change (Gemini only)
}

// Image is a finished picture.
type Image struct {
	Type string // "image/png", ...
	Data []byte
}

// MakesImages reports whether Ivme can make pictures with this provider.
func MakesImages(id string) bool { return id == "gemini" || id == "openai" || id == "custom" }

// geminiBase is Gemini's own API: its OpenAI-compatible one lives below it.
func geminiBase(acc Account) string { return strings.TrimSuffix(acc.base(), "/openai") }

func authorize(req *http.Request, acc Account) {
	switch {
	case acc.Key == "":
	case acc.Provider.ID == "gemini":
		req.Header.Set("x-goog-api-key", acc.Key)
	default:
		req.Header.Set("Authorization", "Bearer "+acc.Key)
	}
}

// ImageModels lists the account's models that make pictures. Asking the
// provider keeps the list right when models come and go.
func (c *Client) ImageModels(ctx context.Context, acc Account) ([]Model, error) {
	if !MakesImages(acc.Provider.ID) || acc.base() == "" {
		return nil, nil
	}
	url := acc.base() + "/models"
	if acc.Provider.ID == "gemini" {
		url = geminiBase(acc) + "/models?pageSize=1000"
	}
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	authorize(req, acc)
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
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			Name        string   `json:"name"`
			DisplayName string   `json:"displayName"`
			Methods     []string `json:"supportedGenerationMethods"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&body); err != nil {
		return nil, fmt.Errorf("unexpected model list: %w", err)
	}
	var out []Model
	for _, m := range body.Models {
		id := strings.TrimPrefix(m.Name, "models/")
		if strings.Contains(id, "image") && contains(m.Methods, "generateContent") {
			out = append(out, Model{ID: id, Name: m.DisplayName})
		}
	}
	for _, m := range body.Data {
		l := strings.ToLower(m.ID)
		if strings.Contains(l, "gpt-image") || (acc.Provider.Custom && (strings.Contains(l, "image") || strings.Contains(l, "flux") || strings.Contains(l, "diffusion") || strings.Contains(l, "sdxl"))) {
			out = append(out, Model{ID: m.ID})
		}
	}
	// The first one is the default: the newest, but not the priciest or a preview.
	rank := func(id string) int {
		n := 0
		if strings.Contains(id, "pro") {
			n += 2
		}
		if strings.Contains(id, "preview") {
			n++
		}
		return n
	}
	sort.SliceStable(out, func(i, j int) bool {
		if a, b := rank(out[i].ID), rank(out[j].ID); a != b {
			return a < b
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// MakeImage asks the model for one picture.
func (c *Client) MakeImage(ctx context.Context, acc Account, model string, r ImageRequest) (*Image, error) {
	if !MakesImages(acc.Provider.ID) {
		return nil, errors.New("this provider cannot make pictures in Ivme")
	}
	if acc.base() == "" {
		return nil, errors.New("enter the server address first")
	}
	if acc.Key == "" && !acc.Provider.Custom {
		return nil, errors.New("add an API key first")
	}
	if acc.Provider.ID == "gemini" {
		return c.geminiImage(ctx, acc, model, r)
	}
	if r.Source != "" {
		return nil, errors.New("only Gemini models can change a picture here")
	}
	return c.openaiImage(ctx, acc, model, r)
}

// postJSON sends v and decodes the answer. Only a refusal because of load is
// tried again: after other failures the picture may already have been paid for.
func (c *Client) postJSON(ctx context.Context, acc Account, url string, v, into any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	for try := 0; ; try++ {
		req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		authorize(req, acc)
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return err
		}
		if resp.StatusCode == 200 {
			err = json.NewDecoder(io.LimitReader(resp.Body, 128<<20)).Decode(into)
			resp.Body.Close()
			return err
		}
		perr := providerError(resp)
		resp.Body.Close()
		if resp.StatusCode != 503 || try >= 2 {
			return perr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(RetryDelay * time.Duration(1+try*2)):
		}
	}
}

func (c *Client) geminiImage(ctx context.Context, acc Account, model string, r ImageRequest) (*Image, error) {
	parts := []any{map[string]any{"text": r.Prompt}}
	if r.Source != "" {
		typ, data, ok := dataURL(r.Source)
		if !ok {
			return nil, errors.New("the picture could not be read")
		}
		parts = append(parts, map[string]any{"inlineData": map[string]string{"mimeType": typ, "data": data}})
	}
	conf := map[string]any{"responseModalities": []string{"TEXT", "IMAGE"}}
	if r.Aspect != "" {
		conf["imageConfig"] = map[string]string{"aspectRatio": r.Aspect}
	}
	var res struct {
		Candidates []struct {
			FinishReason  string `json:"finishReason"`
			FinishMessage string `json:"finishMessage"`
			Content       struct {
				Parts []struct {
					Text       string `json:"text"`
					Thought    bool   `json:"thought"`
					InlineData *struct {
						MimeType string `json:"mimeType"`
						Data     []byte `json:"data"`
					} `json:"inlineData"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
		PromptFeedback struct {
			BlockReason string `json:"blockReason"`
		} `json:"promptFeedback"`
	}
	err := c.postJSON(ctx, acc, geminiBase(acc)+"/models/"+model+":generateContent", map[string]any{
		"contents":         []any{map[string]any{"role": "user", "parts": parts}},
		"generationConfig": conf,
	}, &res)
	if err != nil {
		return nil, err
	}
	why := res.PromptFeedback.BlockReason
	for _, cand := range res.Candidates {
		for _, p := range cand.Content.Parts {
			if p.Thought {
				continue // a draft, not the result
			}
			if p.InlineData != nil && len(p.InlineData.Data) > 0 {
				return checked(p.InlineData.Data)
			}
			if p.Text != "" {
				why = p.Text
			}
		}
		if why == "" {
			why = cand.FinishMessage
		}
		if why == "" {
			why = cand.FinishReason
		}
	}
	return nil, noPicture(why)
}

func (c *Client) openaiImage(ctx context.Context, acc Account, model string, r ImageRequest) (*Image, error) {
	size := "1024x1024"
	switch r.Aspect {
	case "3:2", "16:9":
		size = "1536x1024"
	case "2:3", "9:16":
		size = "1024x1536"
	}
	req := map[string]any{"model": model, "prompt": r.Prompt, "n": 1, "size": size}
	if acc.Provider.Custom {
		req["response_format"] = "b64_json" // OpenAI's own models always do this and refuse the field
	}
	var res struct {
		Data []struct {
			B64 string `json:"b64_json"`
		} `json:"data"`
	}
	if err := c.postJSON(ctx, acc, acc.base()+"/images/generations", req, &res); err != nil {
		return nil, err
	}
	if len(res.Data) == 0 || res.Data[0].B64 == "" {
		return nil, noPicture("")
	}
	b, err := base64.StdEncoding.DecodeString(res.Data[0].B64)
	if err != nil {
		return nil, err
	}
	return checked(b)
}

func noPicture(why string) error {
	if len(why) > 300 {
		why = strings.ToValidUTF8(why[:300], "") + "…"
	}
	if why == "" {
		return errors.New("the model sent no picture")
	}
	return errors.New("the model sent no picture: " + why)
}

// checked goes by the bytes, not by what the server says, so nothing but a
// picture is ever saved and shown.
func checked(b []byte) (*Image, error) {
	switch typ := http.DetectContentType(b); typ {
	case "image/png", "image/jpeg", "image/webp":
		return &Image{Type: typ, Data: b}, nil
	}
	return nil, noPicture("unknown file type")
}

package cloud

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// Claude models are called through the official Anthropic SDK.

func (c *Client) anthropic(acc Account) anthropic.Client {
	opts := []option.RequestOption{option.WithAPIKey(acc.Key), option.WithHTTPClient(c.HTTP)}
	if acc.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(acc.BaseURL)) // tests and gateways
	}
	return anthropic.NewClient(opts...)
}

// modelInfo remembers what each Claude model supports, from the Models API.
var modelInfo sync.Map // id -> anthropic.ModelInfo

func (c *Client) anthropicModels(ctx context.Context, acc Account) ([]Model, error) {
	client := c.anthropic(acc)
	pager := client.Models.ListAutoPaging(ctx, anthropic.ModelListParams{})
	var out []Model
	for pager.Next() {
		info := pager.Current()
		if info.Lifecycle == "retired" {
			continue
		}
		modelInfo.Store(info.ID, info)
		out = append(out, Model{ID: info.ID, Name: info.DisplayName,
			Vision: info.Capabilities.ImageInput.Supported, PDF: info.Capabilities.PDFInput.Supported})
	}
	if err := pager.Err(); err != nil {
		return nil, anthropicError(err)
	}
	return out, nil
}

func (c *Client) info(ctx context.Context, acc Account, model string) (anthropic.ModelInfo, bool) {
	if v, ok := modelInfo.Load(model); ok {
		return v.(anthropic.ModelInfo), true
	}
	client := c.anthropic(acc)
	info, err := client.Models.Get(ctx, model, anthropic.ModelGetParams{})
	if err != nil {
		return anthropic.ModelInfo{}, false
	}
	modelInfo.Store(model, *info)
	return *info, true
}

// withFallback lists the models whose refused requests can be answered by
// another model on the server ("fallbacks": "default").
var withFallback = map[string]bool{
	"claude-fable-5-2": true, "claude-fable-5-1": true, "claude-opus-5-5": true, "claude-opus-5": true, "claude-sonnet-5-5": true,
}

func (c *Client) anthropicChat(ctx context.Context, acc Account, model string, msgs []Message, out *Writer, opt Options) error {
	params := anthropic.BetaMessageNewParams{Model: model, MaxTokens: 64000}
	if opt.Short {
		params.MaxTokens = 2048
	}
	for _, m := range msgs {
		ps, err := m.parts()
		if err != nil {
			return err
		}
		switch m.Role {
		case "system":
			for _, p := range ps {
				if p.Text != "" {
					params.System = append(params.System, anthropic.BetaTextBlockParam{Text: p.Text})
				}
			}
		case "assistant":
			var blocks []anthropic.BetaContentBlockParamUnion
			for _, p := range ps {
				if p.Text != "" {
					blocks = append(blocks, anthropic.NewBetaTextBlock(p.Text))
				}
			}
			if len(blocks) > 0 {
				params.Messages = append(params.Messages, anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{Content: blocks}})
			}
		default:
			blocks, err := anthropicBlocks(ps)
			if err != nil {
				return err
			}
			params.Messages = append(params.Messages, anthropic.NewBetaUserMessage(blocks...))
		}
	}
	if len(params.Messages) == 0 {
		return errors.New("no messages")
	}

	if info, ok := c.info(ctx, acc, model); ok {
		if info.MaxTokens > 0 && info.MaxTokens < params.MaxTokens {
			params.MaxTokens = info.MaxTokens
		}
		if opt.Short {
			// A chat title: little thinking, nothing to show.
			if info.Capabilities.Effort.Low.Supported {
				params.OutputConfig = anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffortLow}
			}
		} else if info.Capabilities.Thinking.Types.Adaptive.Supported {
			// Show a readable summary of the thinking while it happens.
			params.Thinking = anthropic.BetaThinkingConfigParamUnion{OfAdaptive: &anthropic.BetaThinkingConfigAdaptiveParam{
				Display: anthropic.BetaThinkingConfigAdaptiveDisplaySummarized}}
		}
	}
	if withFallback[model] {
		params.Betas = append(params.Betas, anthropic.AnthropicBetaServerSideFallback2026_07_01)
		params.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
	}

	client := c.anthropic(acc)
	stream := client.Beta.Messages.NewStreaming(ctx, params)
	defer stream.Close()
	started := false
	for stream.Next() {
		started = true
		switch ev := stream.Current().AsAny().(type) {
		case anthropic.BetaRawContentBlockDeltaEvent:
			switch ev.Delta.Type {
			case "text_delta":
				out.Text(ev.Delta.Text)
			case "thinking_delta":
				if ev.Delta.Thinking != "" {
					out.Reasoning(ev.Delta.Thinking)
				}
			}
		case anthropic.BetaRawMessageDeltaEvent:
			if ev.Delta.StopReason == anthropic.BetaStopReasonRefusal {
				msg := "Claude declined to answer this request"
				if ev.Delta.StopDetails.Explanation != "" {
					msg += ": " + ev.Delta.StopDetails.Explanation
				}
				out.Fail(errors.New(msg))
			}
		}
	}
	if err := stream.Err(); err != nil {
		if !started {
			return anthropicError(err)
		}
		if ctx.Err() == nil {
			out.Fail(anthropicError(err))
		}
	}
	out.Done()
	return nil
}

func anthropicBlocks(ps []Part) ([]anthropic.BetaContentBlockParamUnion, error) {
	var blocks []anthropic.BetaContentBlockParamUnion
	var text []anthropic.BetaContentBlockParamUnion
	for _, p := range ps {
		switch p.Type {
		case "image_url":
			if p.ImageURL == nil {
				continue
			}
			mt, data, ok := dataURL(p.ImageURL.URL)
			if !ok {
				return nil, errors.New("images must be sent as data URLs")
			}
			blocks = append(blocks, anthropic.NewBetaImageBlock(anthropic.BetaBase64ImageSourceParam{
				Data: data, MediaType: anthropic.BetaBase64ImageSourceMediaType(mt)}))
		case "file":
			if p.File == nil {
				continue
			}
			mt, data, ok := dataURL(p.File.FileData)
			if !ok || mt != "application/pdf" {
				return nil, errors.New("only PDF files can be attached as documents")
			}
			blocks = append(blocks, anthropic.NewBetaDocumentBlock(anthropic.BetaBase64PDFSourceParam{Data: data}))
		default:
			if strings.TrimSpace(p.Text) != "" {
				text = append(text, anthropic.NewBetaTextBlock(p.Text))
			}
		}
	}
	// Images and documents go before the question about them.
	return append(blocks, text...), nil
}

// anthropicError turns an SDK error into the provider error shape.
func anthropicError(err error) error {
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		msg := apiErr.Error()
		if i := strings.Index(msg, `"message":"`); i >= 0 {
			rest := msg[i+len(`"message":"`):]
			if j := strings.Index(rest, `"`); j >= 0 {
				msg = rest[:j]
			}
		}
		return &Error{Status: apiErr.StatusCode, Message: msg}
	}
	return err
}

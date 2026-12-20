package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"ivme/internal/cloud"
	"ivme/internal/config"
)

// Cloud models: for when a model is too big for this computer, the chat
// can also talk to models on a provider's servers with the user's own key.

// CloudView is a provider as Settings shows it. The key never leaves Ivme.
type CloudView struct {
	cloud.Provider
	KeySet    bool                `json:"keySet"`
	UsesHF    bool                `json:"usesHf,omitempty"` // the Hugging Face token from Settings is used
	Connected bool                `json:"connected"`
	BaseURL   string              `json:"baseUrl,omitempty"`
	Models    []config.CloudModel `json:"models"`
}

// CloudModelView is a cloud model the chat can pick.
type CloudModelView struct {
	config.CloudModel
	Provider     string `json:"provider"`
	ProviderName string `json:"providerName"`
}

// account builds what is needed to call provider id.
func (a *App) account(id string) (cloud.Account, error) {
	p, ok := cloud.Find(id)
	if !ok {
		return cloud.Account{}, errors.New("unknown cloud provider")
	}
	s := a.Cfg.Get()
	acc := s.Cloud[id]
	out := cloud.Account{Provider: p, Key: acc.Key, BaseURL: acc.BaseURL}
	if out.Key == "" && id == "huggingface" {
		out.Key = s.HFToken
	}
	return out, nil
}

func (a *App) cloudViews() []CloudView {
	s := a.Cfg.Get()
	var out []CloudView
	for _, p := range cloud.Providers {
		acc := s.Cloud[p.ID]
		v := CloudView{Provider: p, KeySet: acc.Key != "", BaseURL: acc.BaseURL, Models: acc.Models}
		if v.Models == nil {
			v.Models = []config.CloudModel{}
		}
		if p.ID == "huggingface" && acc.Key == "" && s.HFToken != "" {
			v.UsesHF = true
		}
		v.Connected = v.KeySet || v.UsesHF || (p.Custom && acc.BaseURL != "")
		out = append(out, v)
	}
	return out
}

// cloudModels lists the models picked for the chat, by provider.
func (a *App) cloudModels() []CloudModelView {
	out := []CloudModelView{}
	for _, v := range a.cloudViews() {
		if !v.Connected {
			continue
		}
		for _, m := range v.Models {
			out = append(out, CloudModelView{CloudModel: m, Provider: v.ID, ProviderName: v.Name})
		}
	}
	return out
}

func (a *App) handleCloud(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"providers": a.cloudViews()})
}

// handleCloudSave stores a key, a server address or the picked models.
// Fields left out stay as they are; "forget" removes the provider.
func (a *App) handleCloudSave(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Provider string               `json:"provider"`
		Key      *string              `json:"key"`
		BaseURL  *string              `json:"baseUrl"`
		Models   *[]config.CloudModel `json:"models"`
		Forget   bool                 `json:"forget"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	p, ok := cloud.Find(req.Provider)
	if !ok {
		fail(w, 400, errors.New("unknown cloud provider"))
		return
	}
	if req.BaseURL != nil {
		u := strings.TrimSpace(*req.BaseURL)
		if u != "" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			fail(w, 400, errors.New("the address must start with http:// or https://"))
			return
		}
		*req.BaseURL = strings.TrimRight(u, "/")
	}
	_, err := a.Cfg.Update(func(s *config.Settings) {
		// Copy: other readers may still hold the old map.
		m := make(map[string]config.CloudAccount, len(s.Cloud)+1)
		for k, v := range s.Cloud {
			m[k] = v
		}
		acc := m[p.ID]
		if req.Key != nil {
			acc.Key = strings.TrimSpace(*req.Key)
		}
		if req.BaseURL != nil && p.Custom {
			acc.BaseURL = *req.BaseURL
		}
		if req.Models != nil {
			acc.Models = *req.Models
		}
		if req.Forget {
			delete(m, p.ID)
		} else {
			m[p.ID] = acc
		}
		s.Cloud = m
	})
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{"providers": a.cloudViews()})
}

func (a *App) handleCloudModels(w http.ResponseWriter, r *http.Request) {
	acc, err := a.account(r.URL.Query().Get("provider"))
	if err != nil {
		fail(w, 400, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	models, err := a.Cloud.Models(ctx, acc)
	if err != nil {
		fail(w, cloudStatus(err), err)
		return
	}
	if models == nil {
		models = []cloud.Model{}
	}
	writeJSON(w, 200, map[string]any{"models": models})
}

func (a *App) handleCloudChat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Provider string          `json:"provider"`
		Model    string          `json:"model"`
		Messages []cloud.Message `json:"messages"`
		Short    bool            `json:"short"`
	}
	// Images and PDFs make big requests.
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<20)).Decode(&req); err != nil {
		fail(w, 400, err)
		return
	}
	acc, err := a.account(req.Provider)
	if err != nil {
		fail(w, 400, err)
		return
	}
	if req.Model == "" {
		fail(w, 400, errors.New("choose a model"))
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		fail(w, 500, errors.New("streaming unsupported"))
		return
	}
	started := false
	out := cloud.NewWriter(w, func() {
		if !started {
			started = true
		}
		fl.Flush()
	})
	// Headers are sent with the first chunk, so an immediate refusal (a bad
	// key) can still be answered with a proper status.
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	a.lastAPI.Store(time.Now().UnixNano())
	if err := a.Cloud.Chat(r.Context(), acc, req.Model, req.Messages, out, cloud.Options{Short: req.Short}); err != nil {
		if started {
			out.Fail(err)
			out.Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fail(w, cloudStatus(err), err)
		return
	}
}

func cloudStatus(err error) int {
	var ce *cloud.Error
	if errors.As(err, &ce) && ce.Status >= 400 && ce.Status < 600 {
		if ce.Status == 401 || ce.Status == 403 {
			return 401
		}
		return ce.Status
	}
	return 502
}

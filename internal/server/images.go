package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ivme/internal/cloud"
)

// Pictures are kept in <data>/images: the picture and a small JSON file with
// its prompt next to it.

// ImageView is a saved picture.
type ImageView struct {
	ID       string    `json:"id"`
	File     string    `json:"file"`
	Prompt   string    `json:"prompt"`
	Style    string    `json:"style,omitempty"`
	Aspect   string    `json:"aspect,omitempty"`
	Provider string    `json:"provider"`
	Model    string    `json:"model"`
	Created  time.Time `json:"created"`
}

var imageExt = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp"}

func (a *App) imagesDir() string { return filepath.Join(a.DataDir, "images") }

func (a *App) images() []ImageView {
	out := []ImageView{}
	entries, _ := os.ReadDir(a.imagesDir())
	for _, e := range entries {
		id, isMeta := strings.CutSuffix(e.Name(), ".json")
		if !isMeta || !chatID.MatchString(id) {
			continue
		}
		if v, err := a.image(id); err == nil {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}

// image reads one picture's details; its file name is checked, not trusted.
func (a *App) image(id string) (ImageView, error) {
	var v ImageView
	if !chatID.MatchString(id) {
		return v, errors.New("bad image id")
	}
	b, err := os.ReadFile(filepath.Join(a.imagesDir(), id+".json"))
	if err != nil {
		return v, errors.New("image not found")
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return v, err
	}
	v.ID = id
	for _, ext := range imageExt {
		if v.File == id+ext {
			return v, nil
		}
	}
	return v, errors.New("image not found")
}

func (a *App) handleImages(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"images": a.images()})
}

func (a *App) handleImageFile(w http.ResponseWriter, r *http.Request) {
	v, err := a.image(r.PathValue("id"))
	if err != nil {
		fail(w, 404, err)
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Other websites may not embed the user's pictures.
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	http.ServeFile(w, r, filepath.Join(a.imagesDir(), v.File))
}

func (a *App) handleImageDelete(w http.ResponseWriter, r *http.Request) {
	v, err := a.image(r.PathValue("id"))
	if err != nil {
		fail(w, 404, err)
		return
	}
	if err := os.Remove(filepath.Join(a.imagesDir(), v.File)); err != nil && !os.IsNotExist(err) {
		fail(w, 500, err)
		return
	}
	os.Remove(filepath.Join(a.imagesDir(), v.ID+".json"))
	w.WriteHeader(204)
}

// handleImageModels lists the picture models of every connected provider.
func (a *App) handleImageModels(w http.ResponseWriter, r *http.Request) {
	type model struct {
		cloud.Model
		Provider     string `json:"provider"`
		ProviderName string `json:"providerName"`
		Edit         bool   `json:"edit"` // can change a given picture
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	var views []CloudView
	for _, v := range a.cloudViews() {
		if v.Connected && cloud.MakesImages(v.ID) {
			views = append(views, v)
		}
	}
	lists := make([][]cloud.Model, len(views))
	errs := make([]error, len(views))
	var wg sync.WaitGroup
	for i, v := range views {
		wg.Add(1)
		go func() {
			defer wg.Done()
			acc, err := a.account(v.ID)
			if err == nil {
				lists[i], err = a.Cloud.ImageModels(ctx, acc)
			}
			errs[i] = err
		}()
	}
	wg.Wait()
	models := []model{}
	failed := []map[string]string{}
	for i, v := range views {
		for _, m := range lists[i] {
			models = append(models, model{m, v.ID, v.Name, v.ID == "gemini"})
		}
		if errs[i] != nil {
			failed = append(failed, map[string]string{"provider": v.ID, "providerName": v.Name, "error": errs[i].Error()})
		}
	}
	writeJSON(w, 200, map[string]any{"models": models, "failed": failed})
}

var aspects = map[string]bool{"": true, "1:1": true, "3:2": true, "2:3": true, "16:9": true, "9:16": true}

func (a *App) handleImageMake(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Provider string `json:"provider"`
		Model    string `json:"model"`
		Prompt   string `json:"prompt"` // what the user wrote
		Style    string `json:"style"`  // the style's id, to show it again
		Extra    string `json:"extra"`  // the style's words, added for the model
		Aspect   string `json:"aspect"`
		Source   string `json:"source"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20)).Decode(&req); err != nil {
		fail(w, 400, err)
		return
	}
	req.Prompt = strings.TrimSpace(req.Prompt)
	if req.Prompt == "" || req.Model == "" || strings.ContainsAny(req.Model, "?#") || strings.Contains(req.Model, "..") || !aspects[req.Aspect] {
		fail(w, 400, errors.New("describe the picture and choose a model"))
		return
	}
	prompt := req.Prompt
	if req.Extra != "" {
		prompt += "\n\n" + req.Extra
	}
	var img *cloud.Image
	if req.Provider == localProvider {
		data, code, err := a.drawHere(r.Context(), req.Model, prompt, req.Aspect)
		if err != nil {
			fail(w, code, err)
			return
		}
		img = &cloud.Image{Type: "image/png", Data: data}
	} else {
		acc, err := a.account(req.Provider)
		if err != nil {
			fail(w, 400, err)
			return
		}
		img, err = a.Cloud.MakeImage(r.Context(), acc, req.Model, cloud.ImageRequest{Prompt: prompt, Aspect: req.Aspect, Source: req.Source})
		if err != nil {
			fail(w, cloudStatus(err), err)
			return
		}
	}
	now := time.Now()
	id := strconv.FormatInt(now.UnixNano(), 36)
	v := ImageView{ID: id, File: id + imageExt[img.Type], Prompt: req.Prompt, Style: req.Style, Aspect: req.Aspect,
		Provider: req.Provider, Model: req.Model, Created: now}
	meta, _ := json.Marshal(v)
	dir := a.imagesDir()
	err := os.MkdirAll(dir, 0o755)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, v.File), img.Data, 0o600)
	}
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, id+".json"), meta, 0o600)
	}
	if err != nil {
		fail(w, 500, err)
		return
	}
	writeJSON(w, 200, v)
}

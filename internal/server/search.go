package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"ivme/internal/websearch"
)

// handleSearch looks a query up for the chat. It only runs when the user
// turned web search on or asked for it in the message.
func (a *App) handleSearch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query  string `json:"query"`
		Lang   string `json:"lang"`
		Budget int    `json:"budget"` // characters the model has room for
	}
	if err := decode(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	q := strings.Join(strings.Fields(req.Query), " ")
	if q == "" {
		fail(w, 400, errors.New("nothing to search for"))
		return
	}
	if utf8.RuneCountInString(q) > 300 {
		q = string([]rune(q)[:300])
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	res, from, err := a.Web.Search(ctx, q, req.Lang, min(max(req.Budget, 2000), 24000))
	if err != nil {
		code := 502
		if errors.Is(err, websearch.ErrBlocked) {
			code = 429
		}
		fail(w, code, err)
		return
	}
	if res == nil {
		res = []websearch.Result{}
	}
	writeJSON(w, 200, map[string]any{"query": q, "from": from, "results": res})
}

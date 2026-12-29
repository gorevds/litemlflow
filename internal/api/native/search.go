package native

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gorevds/litemlflow/internal/store"
)

type searchLimits struct{ experiments, runs, prompts int }

// localSearch finds experiments, runs and prompts of one workspace by name.
// It backs both the global search and the peer-facing federated search.
// kind is "", "all", "experiments", "runs" or "prompts".
func (h *Handler) localSearch(ctx context.Context, ws, q, kind string, lim searchLimits) []searchResultItem {
	want := func(k string) bool { return kind == "" || kind == "all" || kind == k }
	items := []searchResultItem{}
	if want("experiments") {
		filter := ""
		if q != "" {
			filter = "name LIKE '%" + strings.ReplaceAll(q, "'", "''") + "%'"
		}
		res, err := h.Store.SearchExperiments(ctx, store.SearchOptions{
			Filter: filter, MaxResults: lim.experiments, LifecycleStage: "active", WorkspaceID: ws,
		})
		if err == nil {
			for _, e := range res.Items {
				id := strconv.FormatInt(e.ID, 10)
				items = append(items, searchResultItem{Kind: "experiment", ID: id, Name: e.Name, Title: e.Name, URL: "#/experiments/" + id})
			}
		}
	}
	if want("runs") {
		runs, err := h.Store.SearchRunsByName(ctx, ws, q, lim.runs)
		if err == nil {
			for _, run := range runs {
				exp := strconv.FormatInt(run.ExperimentID, 10)
				items = append(items, searchResultItem{
					Kind: "run", ID: run.ID, Name: run.Name, Title: run.Name,
					SubTitle: "exp " + exp, Status: run.Status, ExperimentID: exp,
					URL: "#/experiments/" + exp + "/runs/" + run.ID,
				})
			}
		}
	}
	if want("prompts") {
		prompts, err := h.Store.ListPrompts(ctx, ws)
		if err == nil {
			ql := strings.ToLower(q)
			n := 0
			for _, p := range prompts {
				if n >= lim.prompts {
					break
				}
				if !strings.Contains(strings.ToLower(p.Name), ql) {
					continue
				}
				items = append(items, searchResultItem{
					Kind: "prompt", ID: p.Name, Name: p.Name, Title: p.Name,
					URL: "#/prompts/" + url.PathEscape(p.Name),
				})
				n++
			}
		}
	}
	return items
}

// parseAsOf reads ?as_of=<unix ms>; 0 means "now". A timestamp more than a
// minute ahead is rejected: it is a typo that would silently read as "now".
func parseAsOf(r *http.Request) (int64, error) {
	v := r.URL.Query().Get("as_of")
	if v == "" {
		return 0, nil
	}
	ts, err := strconv.ParseInt(v, 10, 64)
	if err != nil || ts <= 0 {
		return 0, fmt.Errorf("as_of must be positive unix milliseconds")
	}
	if ts > time.Now().Add(time.Minute).UnixMilli() {
		return 0, fmt.Errorf("as_of is in the future")
	}
	return ts, nil
}

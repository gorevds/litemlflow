# UI smoke test

Run after a significant UI change, in light and dark theme and at phone width.

```
make build && ./bin/litemlflow up --data /tmp/lmf-ui
python scripts/demo/seed.py --url http://127.0.0.1:5000
```

The browser console must stay free of errors (a 404 for the note of a run without a note is expected).

## Pages
Experiments, an experiment, a run, Compare, Traces, a trace, Prompts, a prompt, Datasets, Dashboards, Analytics, Webhooks, Federation, About.

## Runs explorer
1. Header cells line up with their columns; clicking a header sorts, clicking again reverses.
2. A plain word filters by run name; `metrics.loss < 1 and attributes.status = 'FINISHED'` filters by value; `loss < 1` shows an error that names the right field.
3. Reload keeps filter, order and the Deleted view. "Load more" appends rows.
4. Select runs → Compare, Tags, Delete, Export JSON. In the delete dialog Enter on Cancel cancels. Deleted runs appear under Deleted and can be restored.
5. Export CSV contains every matching run, not only the loaded page.
6. Hide a column, reload: it stays hidden.

## Run page
1. Hover a chart: crosshair and values. Arrow keys do the same on a focused chart. Try Time, Elapsed, log scale, smoothing.
2. Log metrics to a RUNNING run: numbers and charts follow within 5 seconds.
3. Rename: Enter saves, Escape restores. Star, note, History (as-of snapshot is read-only).
4. Artifacts: open nested folders, preview JSON / CSV / image, download a name with `#` or spaces.

## Traces
1. Send spans with an OpenTelemetry exporter to `/v1/traces`; they appear on the Traces page.
2. A trace with an error opens on the failing span. Arrow keys walk and fold the tree.

## Keyboard
`?` help, `⌘K`/`Ctrl+K` search, `g` + `e`/`t`/`p`/`d` pages, `j`/`k`/`Enter` rows, `/` focuses the filter, `Esc` closes dialogs and menus.

## Embed mode
`/ui/?embed=1#/experiments` hides header and footer.

package codexbridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// ParityCatalog is a copy of the CLI's own model catalog (CODEX_HOME's
// models_cache.json) that model turns run with, through model_catalog_json,
// rewritten so a turn gets what a direct API call gets:
//
//   - no tool_mode: the catalog runs every model code-mode-only, which adds an
//     exec tool (a 7,000-character description) and a wait tool to every turn,
//     tools or not, and hides the client's tools inside exec;
//   - no apply_patch_tool_type and no experimental_supported_tools, which add
//     apply_patch and clock tools;
//   - use_responses_lite off. Without code mode's tools, the lite request
//     format sent the system prompt twice (a 2,649-token prompt cost 5,297
//     input tokens); it also sent parallel_tool_calls false and carried the
//     tools inside the input. Without it the request is the API's own: the
//     system prompt once, the tools as top-level functions,
//     parallel_tool_calls true;
//   - default_verbosity and default_reasoning_level medium, the API's defaults,
//     where the catalog has low.
//
// Measured on 0.174.0 with gpt-6-luna and QuietContext: the turn
// QuietContext describes cost 18 input tokens with it (the request held the
// two messages and nothing else) and 2,152 without it. The copy is rewritten whenever the source changes, so models
// the CLI learns later appear. Control sessions (model/list) run without it,
// so the CLI keeps refreshing the source.
type ParityCatalog struct {
	// Source is the CLI's catalog cache, Dir where the copy is written.
	Source, Dir string
	Logf        func(format string, args ...any)

	mu     sync.Mutex
	mod    time.Time
	size   int64
	path   string
	warned bool
}

// ParityCatalogName is the copy's file name in Dir.
const ParityCatalogName = "codex-parity-catalog.json"

// NewParityCatalog copies codexHome's catalog cache into codexHome itself: the
// one folder outside its own work folder that a Landlock child may read.
func NewParityCatalog(codexHome string, logf func(format string, args ...any)) *ParityCatalog {
	return &ParityCatalog{Source: filepath.Join(codexHome, "models_cache.json"), Dir: codexHome, Logf: logf}
}

// ParityInputLimit bounds a plain turn's input tokens in qualification. The
// turn sends about 20; the context QuietContext and the ParityCatalog remove
// was 2,000 or more, so a CLI that adds it back fails.
const ParityInputLimit = 100

// Path is the copy for the next turn, rewritten first if the source changed;
// "" when there is none (no source yet, or one this code cannot read), which
// keeps the CLI's own catalog. A nil catalog has none.
func (c *ParityCatalog) Path() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	fi, err := os.Stat(c.Source)
	if err != nil {
		c.fail(err)
		return ""
	}
	if c.path != "" && fi.ModTime().Equal(c.mod) && fi.Size() == c.size {
		return c.path
	}
	raw, err := os.ReadFile(c.Source)
	if err == nil {
		raw, err = parityModels(raw)
	}
	var path string
	if err == nil {
		path, err = writeAtomic(c.Dir, ParityCatalogName, raw)
	}
	if err != nil {
		c.fail(err)
		// A copy already written stays good for the models it lists.
		return c.path
	}
	c.mod, c.size, c.path, c.warned = fi.ModTime(), fi.Size(), path, false
	return c.path
}

func (c *ParityCatalog) fail(err error) {
	if !c.warned && c.Logf != nil {
		c.Logf("codex-bridge: no parity catalog (%v): turns keep the CLI's catalog, with code mode and its injected tools", err)
	}
	c.warned = true
}

// parityModels rewrites a models_cache.json as a model_catalog_json body.
// Fields it does not change pass through as the CLI wrote them.
func parityModels(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var src struct {
		Models []map[string]any `json:"models"`
	}
	if err := dec.Decode(&src); err != nil {
		return nil, err
	}
	if len(src.Models) == 0 {
		return nil, errors.New("the CLI's catalog lists no models")
	}
	for _, m := range src.Models {
		delete(m, "tool_mode")
		delete(m, "apply_patch_tool_type")
		m["experimental_supported_tools"] = []any{}
		m["use_responses_lite"] = false
		if v, _ := m["support_verbosity"].(bool); v {
			m["default_verbosity"] = "medium"
		}
		if slices.Contains(effortLevels(m), "medium") {
			m["default_reasoning_level"] = "medium"
		}
	}
	return json.Marshal(map[string]any{"models": src.Models})
}

// effortLevels are the efforts a catalog row offers.
func effortLevels(m map[string]any) []string {
	rows, _ := m["supported_reasoning_levels"].([]any)
	var out []string
	for _, r := range rows {
		switch v := r.(type) {
		case string:
			out = append(out, v)
		case map[string]any:
			if e, ok := v["effort"].(string); ok {
				out = append(out, e)
			}
		}
	}
	return out
}

// writeAtomic replaces dir/name in one rename, so a child starting meanwhile
// reads the old copy or the new one, never half of one.
func writeAtomic(dir, name string, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, name+".*")
	if err != nil {
		return "", err
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr == nil {
		werr = cerr
	}
	path := filepath.Join(dir, name)
	if werr == nil {
		werr = os.Rename(tmp.Name(), path)
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
		return "", werr
	}
	return path, nil
}

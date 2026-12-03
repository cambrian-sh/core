package llm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// Record and replay of model outputs (ADR-0195 D8 item 3, as amended by the owner
// on 3 Dec 2026; ENG-3423). A hosted model is not bit-for-bit repeatable even at
// temperature 0, so a run is repeated exactly by serving the outputs it recorded.
//
// The layer sits in Provider.decorate right outside the health layer, so every
// model call crosses it: the kernel's organs through Acquire and the agents through
// the gateway's GenerateOn/StreamOn. The run trace, the meter, the context guard
// and the schema repair stay outside it and run on a replayed reply exactly as on
// a live one (a repair is its own request and is recorded and replayed as such).
//
//   - record: the call goes to the model; a successful reply is written to the
//     directory as one JSON file named by the request's key and its occurrence
//     (the n-th identical request in this process), with the model id configured
//     and reported, the prompt version (hash of the system blocks), the
//     tool-schema version (hash of the tool definitions), the inputs (the request
//     and a hash per message) and the whole response.
//   - replay: the call never reaches the model. The recording for the same key and
//     occurrence is served. With none, the call is refused with ErrReplayMiss and
//     the divergence is reported: the nearest recording for the same model and the
//     first part of the request that differs.
//
// The key hashes what decides the model's output: the configured model id, the
// system blocks, the messages, the tools, the tool choice, the response schema,
// the options and the provider extensions. Not the generator id (a deployment
// name) and not the purpose (attribution only), so a run recorded on one
// deployment replays on another that runs the same model.

// ErrReplayMiss is the refusal of a replayed call that has no recording. It is
// the request's fault: never a fallback, never a breaker event.
var ErrReplayMiss = errors.New("llm replay: no recorded output for this request")

// Replay modes (execution.llm.replay.mode).
const (
	ReplayOff    = "off"
	ReplayRecord = "record"
	ReplayReplay = "replay"
)

const replayRecordVersion = 1

// RecordReplay is the store shared by every generator of one Provider.
type RecordReplay struct {
	mode string
	dir  string
	log  *slog.Logger

	mu    sync.Mutex
	seen  map[string]int // occurrences of each key in this process
	first bool           // a divergence has been reported
	index []replayIndexEntry
	built bool
}

// NewRecordReplay returns the store for mode ("record" or "replay") over dir, or
// nil for "off"/"". Record creates dir; replay requires it to exist.
func NewRecordReplay(mode, dir string, log *slog.Logger) (*RecordReplay, error) {
	switch mode {
	case "", ReplayOff:
		return nil, nil
	case ReplayRecord:
		if dir == "" {
			return nil, errors.New("llm replay: record needs a directory")
		}
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("llm replay: %w", err)
		}
	case ReplayReplay:
		if dir == "" {
			return nil, errors.New("llm replay: replay needs a directory")
		}
		st, err := os.Stat(dir)
		if err != nil {
			return nil, fmt.Errorf("llm replay: recordings directory: %w", err)
		}
		if !st.IsDir() {
			return nil, fmt.Errorf("llm replay: %s is not a directory", dir)
		}
	default:
		return nil, fmt.Errorf("llm replay: unknown mode %q (off, record, replay)", mode)
	}
	if log == nil {
		log = slog.Default()
	}
	return &RecordReplay{mode: mode, dir: dir, log: log, seen: map[string]int{}}, nil
}

// WithRecordReplay installs record or replay on every generator the Provider
// builds. Constructor-injected (AGENTS.md §2.3). nil ⇒ off.
func WithRecordReplay(rr *RecordReplay) ProviderOption {
	return func(p *Provider) { p.replay = rr }
}

// Mode is the store's mode.
func (rr *RecordReplay) Mode() string { return rr.mode }

// wrap puts the layer around one generator.
func (rr *RecordReplay) wrap(inner domain.Generator, id, model, purpose string) domain.Generator {
	return &replayGenerator{inner: inner, rr: rr, id: id, model: model, purpose: purpose}
}

// ── keys and records ─────────────────────────────────────────────────────────

// replayRequest is the canonical form of a request that decides its key. Field
// order is fixed by the struct; maps (extensions) are encoded with sorted keys.
type replayRequest struct {
	Model          string                     `json:"model"`
	System         []domain.SystemBlock       `json:"system,omitempty"`
	Messages       []domain.ModelMessage      `json:"messages,omitempty"`
	Tools          []domain.ToolDefinition    `json:"tools,omitempty"`
	ToolChoice     domain.ToolChoice          `json:"tool_choice"`
	ResponseSchema *domain.ResponseSchema     `json:"response_schema,omitempty"`
	Options        domain.RequestOptions      `json:"options"`
	CacheTTL       domain.CacheTTL            `json:"cache_ttl,omitempty"`
	Extensions     map[string]json.RawMessage `json:"extensions,omitempty"`
}

// replayParts are the hashes the divergence report compares part by part.
type replayParts struct {
	Key           string   `json:"key"`
	PromptVersion string   `json:"prompt_version"`      // the system blocks
	ToolSchema    string   `json:"tool_schema_version"` // the tool definitions
	Options       string   `json:"options"`             // tool choice, schema, options, TTL, extensions
	Inputs        string   `json:"inputs"`              // all messages
	MessageHashes []string `json:"message_hashes"`
}

func sha(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		// Only unencodable values (channels, funcs) fail; none are in a request.
		b = []byte(fmt.Sprintf("%#v", v))
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func partsOf(model string, req domain.GenerateRequest) (replayRequest, replayParts) {
	canon := replayRequest{Model: model, System: req.System, Messages: req.Messages, Tools: req.Tools,
		ToolChoice: req.ToolChoice, ResponseSchema: req.ResponseSchema, Options: req.Options,
		CacheTTL: req.CacheTTL, Extensions: req.ProviderExtensions}
	msgs := make([]string, len(req.Messages))
	for i, m := range req.Messages {
		msgs[i] = sha(m)
	}
	return canon, replayParts{
		Key:           sha(canon),
		PromptVersion: sha(req.System),
		ToolSchema:    sha(req.Tools),
		Options: sha([]any{req.ToolChoice, req.ResponseSchema, req.Options, req.CacheTTL,
			req.ProviderExtensions}),
		Inputs:        sha(req.Messages),
		MessageHashes: msgs,
	}
}

// replayRecord is one recorded call, the file's whole content.
type replayRecord struct {
	Version       int                     `json:"version"`
	Occurrence    int                     `json:"occurrence"`
	Generator     string                  `json:"generator"`
	Purpose       string                  `json:"purpose"`
	Model         string                  `json:"model"`
	ResponseModel string                  `json:"response_model,omitempty"`
	Parts         replayParts             `json:"parts"`
	Request       replayRequest           `json:"request"`
	Response      domain.GenerateResponse `json:"response"`
	RecordedAt    time.Time               `json:"recorded_at"`
}

func (rr *RecordReplay) fileName(key string, occurrence int) string {
	return filepath.Join(rr.dir, key+"-"+strconv.Itoa(occurrence)+".json")
}

// next returns the occurrence index of this call of key (0 for the first).
func (rr *RecordReplay) next(key string) int {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	n := rr.seen[key]
	rr.seen[key] = n + 1
	return n
}

func (rr *RecordReplay) store(g *replayGenerator, canon replayRequest, parts replayParts, occ int, resp domain.GenerateResponse) {
	rec := replayRecord{Version: replayRecordVersion, Occurrence: occ, Generator: g.id, Purpose: g.purpose,
		Model: g.model, ResponseModel: resp.Model, Parts: parts, Request: canon, Response: resp,
		RecordedAt: time.Now().UTC()}
	b, err := json.MarshalIndent(rec, "", " ")
	if err == nil {
		path := rr.fileName(parts.Key, occ)
		tmp := path + ".tmp"
		if err = os.WriteFile(tmp, b, 0o640); err == nil {
			err = os.Rename(tmp, path)
		}
	}
	if err != nil {
		// Recording is best-effort for the call (the model already answered and the
		// caller gets its reply), but loud: a run with a missing recording cannot
		// be replayed exactly.
		rr.log.Error("llm_replay_record_failed", "generator", g.id, "purpose", g.purpose, "key", parts.Key, "err", err)
	}
}

func (rr *RecordReplay) load(key string, occ int) (domain.GenerateResponse, bool) {
	b, err := os.ReadFile(rr.fileName(key, occ))
	if err != nil {
		return domain.GenerateResponse{}, false
	}
	var rec replayRecord
	if err := json.Unmarshal(b, &rec); err != nil || rec.Version != replayRecordVersion {
		return domain.GenerateResponse{}, false
	}
	return rec.Response, true
}

// ── the divergence report ────────────────────────────────────────────────────

type replayIndexEntry struct {
	file    string
	model   string
	purpose string
	occ     int
	parts   replayParts
}

func (rr *RecordReplay) buildIndex() {
	if rr.built {
		return
	}
	rr.built = true
	entries, err := os.ReadDir(rr.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(rr.dir, e.Name()))
		if err != nil {
			continue
		}
		var rec replayRecord
		if json.Unmarshal(b, &rec) != nil || rec.Version != replayRecordVersion {
			continue
		}
		rr.index = append(rr.index, replayIndexEntry{file: e.Name(), model: rec.Model, purpose: rec.Purpose,
			occ: rec.Occurrence, parts: rec.Parts})
	}
	sort.Slice(rr.index, func(i, j int) bool { return rr.index[i].file < rr.index[j].file })
}

// divergence describes why a request has no recording: the nearest recording for
// the same model and the first part of the request that differs from it.
func (rr *RecordReplay) divergence(model string, parts replayParts, occ int, req domain.GenerateRequest) string {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	rr.buildIndex()
	recorded := 0
	var best *replayIndexEntry
	bestScore := -1
	for i := range rr.index {
		e := &rr.index[i]
		if e.parts.Key == parts.Key {
			recorded++
			continue
		}
		if e.model != model {
			continue
		}
		score := commonPrefix(e.parts.MessageHashes, parts.MessageHashes) * 8
		if e.parts.PromptVersion == parts.PromptVersion {
			score += 4
		}
		if e.parts.ToolSchema == parts.ToolSchema {
			score += 2
		}
		if e.parts.Options == parts.Options {
			score++
		}
		if score > bestScore {
			best, bestScore = e, score
		}
	}
	if recorded > 0 {
		return fmt.Sprintf("the request was recorded %d time(s); this is call %d of it", recorded, occ+1)
	}
	if best == nil {
		return fmt.Sprintf("no recording for model %q", model)
	}
	return fmt.Sprintf("nearest recording %s (purpose %s) differs at %s", best.file, best.purpose,
		firstDifference(best.parts, parts, req))
}

func commonPrefix(a, b []string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

func firstDifference(rec, cur replayParts, req domain.GenerateRequest) string {
	switch {
	case rec.PromptVersion != cur.PromptVersion:
		return "the system instructions"
	case rec.ToolSchema != cur.ToolSchema:
		return "the tool definitions"
	case rec.Options != cur.Options:
		return "the options (tool choice, response schema, sampling, output cap or extensions)"
	}
	k := commonPrefix(rec.MessageHashes, cur.MessageHashes)
	if k < len(cur.MessageHashes) {
		return fmt.Sprintf("message %d (%s)", k, req.Messages[k].Role)
	}
	return fmt.Sprintf("the message count (recorded %d, now %d)", len(rec.MessageHashes), len(cur.MessageHashes))
}

func (rr *RecordReplay) miss(g *replayGenerator, model string, parts replayParts, occ int, req domain.GenerateRequest) error {
	why := rr.divergence(model, parts, occ, req)
	rr.mu.Lock()
	first := !rr.first
	rr.first = true
	rr.mu.Unlock()
	rr.log.Error("llm_replay_divergence", "first", first, "generator", g.id, "purpose", g.purpose,
		"model", model, "key", parts.Key, "occurrence", occ, "why", why)
	return fmt.Errorf("%w (purpose %s, key %s): %s", ErrReplayMiss, g.purpose, parts.Key, why)
}

// ── the generator layer ──────────────────────────────────────────────────────

type replayGenerator struct {
	inner   domain.Generator
	rr      *RecordReplay
	id      string
	model   string
	purpose string
}

// call is the one path every unary port takes.
func (g *replayGenerator) call(ctx context.Context, req domain.GenerateRequest, live func() (domain.GenerateResponse, error)) (domain.GenerateResponse, error) {
	canon, parts := partsOf(g.model, req)
	occ := g.rr.next(parts.Key)
	if g.rr.mode == ReplayReplay {
		if resp, ok := g.rr.load(parts.Key, occ); ok {
			return resp, nil
		}
		return domain.GenerateResponse{}, g.rr.miss(g, g.model, parts, occ, req)
	}
	resp, err := live()
	if err == nil {
		g.rr.store(g, canon, parts, occ, resp)
	}
	return resp, err
}

func (g *replayGenerator) Generate(ctx context.Context, prompt string) (string, error) {
	resp, err := g.call(ctx, domain.UserPrompt(prompt), func() (domain.GenerateResponse, error) {
		out, err := g.inner.Generate(ctx, prompt)
		return domain.GenerateResponse{Text: out}, err
	})
	return resp.Text, err
}

// NativeToolsEnabled forwards the inner generator's capability report.
func (g *replayGenerator) NativeToolsEnabled() bool { return domain.SupportsToolCalling(g.inner) }

func (g *replayGenerator) GenerateWithTools(ctx context.Context, messages []domain.ModelMessage, tools []domain.ToolDefinition) (domain.ModelTurn, error) {
	tg, ok := g.inner.(domain.ToolCallingGenerator)
	if !ok {
		return domain.ModelTurn{}, fmt.Errorf("llm provider: replay-wrapped %T does not implement native tool-calling", g.inner)
	}
	resp, err := g.call(ctx, domain.GenerateRequest{Messages: messages, Tools: tools}, func() (domain.GenerateResponse, error) {
		t, err := tg.GenerateWithTools(ctx, messages, tools)
		return domain.GenerateResponse{Text: t.Text, ToolCalls: t.ToolCalls, StopReason: t.StopReason}, err
	})
	return resp.Turn(), err
}

func (g *replayGenerator) GenerateRequest(ctx context.Context, req domain.GenerateRequest) (domain.GenerateResponse, error) {
	rg, ok := domain.AsRequestGenerator(g.inner)
	if !ok {
		return domain.GenerateResponse{}, fmt.Errorf("llm provider: replay-wrapped %T does not implement GenerateRequest", g.inner)
	}
	return g.call(ctx, req, func() (domain.GenerateResponse, error) { return rg.GenerateRequest(ctx, req) })
}

func (g *replayGenerator) GenerateStream(ctx context.Context, prompt string) (<-chan domain.StreamChunk, error) {
	sg, ok := g.inner.(streamingInner)
	if !ok {
		return nil, fmt.Errorf("llm provider: replay-wrapped %T does not implement streaming", g.inner)
	}
	return g.stream(domain.UserPrompt(prompt), func() (<-chan domain.StreamChunk, error) { return sg.GenerateStream(ctx, prompt) })
}

func (g *replayGenerator) StreamRequest(ctx context.Context, req domain.GenerateRequest) (<-chan domain.StreamChunk, error) {
	rg, ok := domain.AsRequestGenerator(g.inner)
	if !ok {
		return nil, fmt.Errorf("llm provider: replay-wrapped %T does not implement StreamRequest", g.inner)
	}
	return g.stream(req, func() (<-chan domain.StreamChunk, error) { return rg.StreamRequest(ctx, req) })
}

// stream records a live stream when it ends, or serves a recording as a stream:
// the text as one delta, then the final chunk carrying the whole response.
func (g *replayGenerator) stream(req domain.GenerateRequest, live func() (<-chan domain.StreamChunk, error)) (<-chan domain.StreamChunk, error) {
	canon, parts := partsOf(g.model, req)
	occ := g.rr.next(parts.Key)
	if g.rr.mode == ReplayReplay {
		resp, ok := g.rr.load(parts.Key, occ)
		if !ok {
			return nil, g.rr.miss(g, g.model, parts, occ, req)
		}
		out := make(chan domain.StreamChunk, 2)
		if resp.Text != "" {
			out <- domain.StreamChunk{Text: resp.Text}
		}
		final := resp
		out <- domain.StreamChunk{IsFinal: true, Response: &final,
			UsagePromptTokens: resp.Usage.Input, UsageCompletionTokens: resp.Usage.Output,
			UsageTotalTokens: resp.Usage.Input + resp.Usage.Output, UsageCacheReadTokens: resp.Usage.CacheRead}
		close(out)
		return out, nil
	}
	in, err := live()
	if err != nil {
		return nil, err
	}
	out := make(chan domain.StreamChunk, 64)
	go func() {
		defer close(out)
		var text strings.Builder
		var final *domain.GenerateResponse
		var usage domain.GenerateUsage
		failed := false
		for c := range in {
			text.WriteString(c.Text)
			if c.Err != nil {
				failed = true
			}
			if c.Response != nil {
				final = c.Response
			}
			if c.IsFinal {
				usage.Input, usage.Output, usage.CacheRead = c.UsagePromptTokens, c.UsageCompletionTokens, c.UsageCacheReadTokens
			}
			out <- c
		}
		if failed {
			return // a broken stream is not an output to replay
		}
		resp := domain.GenerateResponse{Text: text.String(), Usage: usage}
		if final != nil {
			resp = *final
			if resp.Text == "" {
				resp.Text = text.String()
			}
		}
		g.rr.store(g, canon, parts, occ, resp)
	}()
	return out, nil
}

func (g *replayGenerator) Capabilities() domain.Capabilities { return capabilitiesOf(g.inner) }

func (g *replayGenerator) RequestsEnabled() bool {
	_, ok := domain.AsRequestGenerator(g.inner)
	return ok
}

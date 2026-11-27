package gateway

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/usage"
)

// The gateway makes music asynchronously, mirroring the videos API:
//   - POST /v1/audio/music              starts a music job and returns its stateless id
//   - GET  /v1/audio/music/{id}         polls status (queued, in_progress, completed, failed)
//   - GET  /v1/audio/music/{id}/content streams the finished audio bytes (default audio/mpeg)
//
// Music generation takes tens of seconds (MiniMax Music 3.0, ElevenLabs Music,
// Suno, etc.) and carries vendor-specific fields such as lyrics,
// is_instrumental, tags, duration, or reference audio. A stateless id
// (music_<provider>.<base64url(vendor_id)>.<started>.<keyMark>) binds polls
// and downloads back to the exact plugin account or key that started the job,
// so the gateway keeps no job state.

const (
	maxMusicBytes = 256 << 20
	musicTimeout  = 5 * time.Minute
)

// Musicmakers are the music-generation models p serves: a plugin's models that
// declare output modality "music" (capabilities.output.music / modalities.output
// containing "music"), staying separate from chat pickers.
func Musicmakers(p provider.Provider) []catalog.Model {
	if p.IsPlugin() {
		return p.PluginMusicmakers()
	}
	return nil
}

// musicBase is the root of a provider's /audio/music API: a plugin's
// plugin://<id>/v1 base, or a custom / remote magpie's OpenAI-style base.
func musicBase(p provider.Provider) string {
	return strings.TrimRight(cmp.Or(p.OpenAIBase(), p.Base(provider.Responses)), "/")
}

// makesMusic reports whether p serves model on /audio/music: a remote magpie,
// or a plugin listing model among its Musicmakers.
func makesMusic(p provider.Provider, model string) bool {
	if p.IsRemoteMagpie() {
		return true
	}
	return slices.ContainsFunc(Musicmakers(p), func(m catalog.Model) bool { return m.ID == model })
}

// bareMusicmaker resolves an unprefixed model id (e.g. "music-3.0") against
// every enabled provider's Musicmakers.
func bareMusicmaker(name string) (provider.Provider, string, bool) {
	if strings.Contains(name, "/") {
		return provider.Provider{}, "", false
	}
	for _, p := range provider.All() {
		if !p.On() || p.DecideOnly() {
			continue
		}
		for _, m := range Musicmakers(p) {
			if m.ID == name {
				return p, name, true
			}
		}
	}
	return provider.Provider{}, "", false
}

// musicID encodes p, the vendor's task id, start time, and key/account mark
// into a stateless magpie music job id.
func musicID(p provider.Provider, theirs string, t time.Time) string {
	return "music_" + p.ID + "." + base64.RawURLEncoding.EncodeToString([]byte(theirs)) + "." + strconv.FormatInt(t.Unix(), 10) + "." + keyMark(p)
}

func parseMusicID(id string) (providerID, vendorID string, started time.Time, by string, ok bool) {
	rest, found := strings.CutPrefix(id, "music_")
	if !found {
		return
	}
	parts := strings.Split(rest, ".")
	if len(parts) != 4 || !idPart.MatchString(parts[0]) || !idPart.MatchString(parts[1]) || !idPart.MatchString(parts[3]) {
		return
	}
	sec, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(raw) == 0 {
		return
	}
	return parts[0], string(raw), time.Unix(sec, 0), parts[3], true
}

// musicMaker finds the exact provider key or plugin account that started id.
func musicMaker(id string) (p provider.Provider, vendorID string, started time.Time, err error) {
	pid, vendorID, started, by, ok := parseMusicID(id)
	if !ok {
		return p, "", started, fmt.Errorf("%q isn't the id of a music job magpie is making", id)
	}
	found, ferr := provider.Find(pid)
	if ferr != nil || !found.IsRemoteMagpie() && len(Musicmakers(*found)) == 0 {
		return p, "", started, fmt.Errorf("no provider %q makes music here", pid)
	}
	q, ok := markedKey(*found, by)
	if !ok {
		return p, "", started, fmt.Errorf("this music job was started with a %s account or key that is no longer on: turn it back on to get it", found.Name)
	}
	return q, vendorID, started, nil
}

func musicURL(p provider.Provider, vendorID, suffix string) string {
	return musicBase(p) + "/audio/music/" + url.PathEscape(vendorID) + suffix
}

func musicAsker(r *http.Request, p provider.Provider) (provider.Provider, string) {
	who, held := accountHolds(r)
	if !held {
		return p, ""
	}
	if !p.IsRemoteMagpie() {
		if p.Key == "" && p.Account == nil || accountAllowed(who, candidate{p: p}) {
			return p, ""
		}
		return p, keyAccountsError(who, p.ID)
	}
	q, ok := allowedKey(who, p, "")
	if !ok {
		return p, keyAccountsError(who, p.ID)
	}
	return q, ""
}

func musicModelHeld(r *http.Request, p provider.Provider, model string) string {
	who, held := keyHolds(r)
	if !held || model != "" && modelAllowed(who, p, model) {
		return ""
	}
	if model == "" {
		return fmt.Sprintf("The gateway key %q may not ask after this music job: %s didn't say which model makes it.", who.KeyName, p.Name)
	}
	return keyModelError(who, p.ID+"/"+model)
}

// composing is a decoded POST /v1/audio/music request.
type composing struct {
	Model  string
	Prompt string
	Lyrics string
	Fields map[string]any
}

var musicMaskedSkip = []string{"model", "response_format", "format", "input_reference", "audio_url", "cover_feature_id"}

func readComposing(r *http.Request) (composing, error) {
	var c composing
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct == "multipart/form-data" {
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			return c, err
		}
		c.Fields = map[string]any{}
		for k, vs := range r.MultipartForm.Value {
			if len(vs) > 0 {
				c.Fields[k] = vs[0]
			}
		}
		for _, field := range []string{"input_reference", "audio", "file"} {
			if fhs := r.MultipartForm.File[field]; len(fhs) > 0 {
				f, err := fhs[0].Open()
				if err != nil {
					return c, err
				}
				data, rerr := io.ReadAll(io.LimitReader(f, 64<<20+1))
				f.Close()
				if rerr != nil {
					return c, rerr
				}
				if len(data) > 64<<20 {
					return c, errors.New("reference audio exceeds 64 MB limit")
				}
				mediaType := strings.TrimSpace(fhs[0].Header.Get("Content-Type"))
				if mediaType == "" || mediaType == "application/octet-stream" {
					mediaType = "audio/mpeg"
				}
				c.Fields["input_reference"] = "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data)
				break
			}
		}
	} else {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return c, err
		}
		if err := json.Unmarshal(body, &c.Fields); err != nil || c.Fields == nil {
			return c, errors.New("the body isn't a JSON object: /v1/audio/music takes {\"model\", \"prompt\", \"lyrics\"…}")
		}
	}
	c.Model, _ = c.Fields["model"].(string)
	c.Model = strings.TrimSpace(c.Model)
	c.Prompt, _ = c.Fields["prompt"].(string)
	c.Lyrics, _ = c.Fields["lyrics"].(string)
	if c.Model == "" {
		return c, errors.New("name the model: \"model\" is a magpie model id, provider/model (minimax-design/music-3.0)")
	}
	ref, _ := c.Fields["input_reference"].(string)
	audioURL, _ := c.Fields["audio_url"].(string)
	if strings.TrimSpace(c.Prompt) == "" && strings.TrimSpace(c.Lyrics) == "" && strings.TrimSpace(ref) == "" && strings.TrimSpace(audioURL) == "" {
		return c, errors.New("provide prompt, lyrics, or a reference audio clip to compose music")
	}
	return c, nil
}

func musicBody(model string, c composing) []byte {
	req := map[string]any{}
	for k, v := range c.Fields {
		req[k] = v
	}
	req["model"] = model
	if c.Prompt != "" {
		req["prompt"] = c.Prompt
	}
	if c.Lyrics != "" {
		req["lyrics"] = c.Lyrics
	}
	b, _ := json.Marshal(req)
	return b
}

func musicObjectAsOurs(b []byte, p provider.Provider, id, fallbackModel string) (map[string]any, string, error) {
	var obj map[string]any
	if err := json.Unmarshal(b, &obj); err != nil || obj == nil {
		return nil, "", fmt.Errorf("%s's answer isn't a music job: %v", p.Name, err)
	}
	obj["id"] = id
	if _, ok := obj["object"]; !ok {
		obj["object"] = "music"
	}
	model, _ := obj["model"].(string)
	model = strings.TrimPrefix(strings.TrimSpace(model), p.ID+"/")
	if model == "" {
		model = fallbackModel
	}
	if model != "" {
		obj["model"] = p.ID + "/" + model
	}
	return obj, model, nil
}

// musicCreate starts an async music generation job and returns its stateless id.
func (s *Server) musicCreate(w http.ResponseWriter, r *http.Request) {
	inputBody, admitted := s.requestBody(w, r, provider.Chat)
	if !admitted {
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(inputBody))
	defer func() {
		if r.MultipartForm != nil {
			r.MultipartForm.RemoveAll()
		}
	}()
	start := time.Now()
	c, err := readComposing(r)
	if err != nil {
		writeError(w, provider.Chat, 400, err.Error())
		return
	}
	who := callerOf(r)
	call := Call{Time: start, From: provider.Chat, Agent: who.agent, Via: who.via, Model: c.Model, headers: headerLogOf(r.Context())}
	usage.Saw(agentOf(r))
	fail := func(code int, msg string) {
		call.Status, call.Error, call.Millis = code, msg, time.Since(start).Milliseconds()
		writeError(w, provider.Chat, code, msg)
		s.record(call)
	}
	if msg, off := idOff(c.Model); off {
		fail(403, msg)
		return
	}
	p, model, ok := provider.Resolve(c.Model)
	if !ok {
		p, model, ok = bareMusicmaker(c.Model)
	}
	if !ok {
		if off, isOff := provider.SwitchedOff(c.Model); isOff {
			fail(404, switchedOff(off, c.Model))
			return
		}
		fail(404, fmt.Sprintf("magpie knows no model %q to make music with", c.Model))
		return
	}
	keyWho, keyHeld := keyHolds(r)
	if keyHeld && !modelAllowed(keyWho, p, model) {
		fail(keyModelRefusal(w, keyWho, c.Model))
		return
	}
	if msg, off := modelOff(p, model, c.Model); off {
		fail(403, msg)
		return
	}
	if !makesMusic(p, model) {
		fail(400, fmt.Sprintf("%s/%s can't make music: no plugin or provider lists it with music output", p.ID, model))
		return
	}
	var keys []candidate
	if !p.IsRemoteMagpie() {
		cs, code, msg := s.onKeys(r, p, model, c.Model)
		if code != 0 {
			fail(code, msg)
			return
		}
		p, keys = cs[0].p, cs[1:]
	} else if keyWho, held := accountHolds(r); held {
		var allowed bool
		if p, allowed = allowedKey(keyWho, p, model); !allowed {
			fail(403, keyAccountsError(keyWho, c.Model))
			return
		}
	}
	call.Provider, call.To = p.ID, provider.Chat

	var hits maskHits
	origPrompt, origLyrics := c.Prompt, c.Lyrics
	if !unmaskedMembers([]provider.Member{{Provider: p, Model: model}}) {
		var unmaskPrompt, unmaskLyrics func()
		if c.Prompt != "" {
			var ph maskHits
			w, c.Prompt, unmaskPrompt, ph, err = redactedPromptHits(r.Context(), w, c.Prompt)
			defer unmaskPrompt()
			hits.add(ph)
		}
		if err == nil && c.Lyrics != "" {
			var lh maskHits
			w, c.Lyrics, unmaskLyrics, lh, err = redactedPromptHits(r.Context(), w, c.Lyrics)
			defer unmaskLyrics()
			hits.add(lh)
		}
		if err == nil {
			extra := map[string]any{}
			for k, v := range c.Fields {
				if k == "prompt" || k == "lyrics" || slices.Contains(musicMaskedSkip, k) {
					continue
				}
				extra[k] = v
			}
			var eh maskHits
			if err = maskStrings(r.Context(), extra, &eh); err == nil {
				for k, v := range extra {
					c.Fields[k] = v
				}
				hits.add(eh)
			}
		}
		if err != nil {
			fail(maskStatus(err), err.Error())
			return
		}
	}
	if hits.n > 0 && c.Prompt == origPrompt && c.Lyrics == origLyrics {
		var done func()
		w, done = restoring(w)
		defer done()
	}
	side := s.beginSide(r, start, call.Model, p.ID, nil)
	masked, noted := noteMaskedUntil(r, "audio", hits, strings.TrimSpace(c.Prompt+"\n"+c.Lyrics), side.id(), p.ID, call.Model)
	side.masked(masked)
	defer func() { noted(call.Provider, model) }()

	ctx, cancel := drawWithin(r.Context(), musicTimeout)
	defer cancel()
	ctx = provider.WithModel(ctx, p.ID, model)
	body := musicBody(model, c)
	at := musicBase(p) + "/audio/music"
	if at == "/audio/music" {
		msg := fmt.Sprintf("%s has no OpenAI-style API for /audio/music", p.Name)
		side.end(p, model, 400, errors.New(msg), Usage{})
		fail(400, msg)
		return
	}
	tried := side.try(candidateOf(p, model))
	b, code, err := s.sendAs(ctx, p, http.MethodPost, at, "application/json", body, true)
	for ; err != nil && len(keys) > 0 && ctx.Err() == nil && keyLacksModel(code, err); keys = keys[1:] {
		p = keys[0].p
		call.Provider = p.ID
		b, code, err = s.sendAs(ctx, p, http.MethodPost, at, "application/json", body, true)
	}
	tried(code, err)
	call.Millis, call.Status = time.Since(start).Milliseconds(), code

	var started map[string]any
	theirs := ""
	if err == nil {
		json.Unmarshal(b, &started)
		if theirs, _ = started["id"].(string); theirs == "" {
			code, err = 502, fmt.Errorf("%s started no music job: its answer had no id", p.Name)
			call.Status = code
		}
	}
	side.end(p, model, call.Status, err, Usage{})
	appendUsage(r, usage.Record{
		RouteID: side.id(), Operation: "generate_content", Time: start,
		Agent: call.Agent, Via: call.Via, Provider: p.ID, Host: p.Where(),
		Model: model, Requested: call.Model, ProviderAccount: accountOf(p),
		Millis: call.Millis, Status: call.Status, Session: sessionOf(r.Header),
	})
	if err != nil {
		call.Error = err.Error()
		s.record(call)
		writeError(w, provider.Chat, code, err.Error())
		return
	}
	s.record(call)
	obj, _, err := musicObjectAsOurs(b, p, musicID(p, theirs, start), model)
	if err != nil {
		writeError(w, provider.Chat, 502, err.Error())
		return
	}
	writeJSON(w, 200, obj)
}

func (s *Server) openAIMusic(ctx context.Context, p provider.Provider, vendorID, id string) (map[string]any, string, int, error) {
	b, code, err := s.sendAs(ctx, p, http.MethodGet, musicURL(p, vendorID, ""), "", nil, true)
	if err != nil {
		return nil, "", code, err
	}
	obj, model, err := musicObjectAsOurs(b, p, id, "")
	if err != nil {
		return nil, "", 502, err
	}
	return obj, model, 200, nil
}

// musicGet polls the status of an async music generation job.
func (s *Server) musicGet(w http.ResponseWriter, r *http.Request) {
	w, done := restoring(w)
	defer done()
	id := r.PathValue("id")
	p, vendorID, _, err := musicMaker(id)
	if err != nil {
		writeError(w, provider.Chat, 404, err.Error())
		return
	}
	p, held := musicAsker(r, p)
	if held != "" {
		writeError(w, provider.Chat, 403, held)
		return
	}
	ctx, cancel := drawWithin(r.Context(), musicTimeout)
	defer cancel()
	obj, model, code, err := s.openAIMusic(ctx, p, vendorID, id)
	if err != nil {
		writeError(w, provider.Chat, code, err.Error())
		return
	}
	if held := musicModelHeld(r, p, model); held != "" {
		writeError(w, provider.Chat, 403, held)
		return
	}
	writeJSON(w, 200, obj)
}

// musicContent streams the generated audio bytes once a music job is complete.
func (s *Server) musicContent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, vendorID, _, err := musicMaker(id)
	if err != nil {
		writeError(w, provider.Chat, 404, err.Error())
		return
	}
	p, held := musicAsker(r, p)
	if held != "" {
		writeError(w, provider.Chat, 403, held)
		return
	}
	ctx, cancel := drawWithin(r.Context(), musicTimeout)
	defer cancel()
	if _, models := keyHolds(r); models {
		_, model, code, err := s.openAIMusic(ctx, p, vendorID, id)
		if err != nil {
			writeError(w, provider.Chat, code, err.Error())
			return
		}
		if held := musicModelHeld(r, p, model); held != "" {
			writeError(w, provider.Chat, 403, held)
			return
		}
	}
	ctx = p.Via(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, musicURL(p, vendorID, "/content"), nil)
	if err != nil {
		writeError(w, provider.Chat, 502, err.Error())
		return
	}
	stampUA(ctx, p, req.Header)
	if p.IsRemoteMagpie() {
		req.Header.Set("User-Agent", "magpie/"+Version)
		passOnCaller(ctx, req)
		passOnUA(req, callerUA(ctx))
	}
	if err := p.Sign(ctx, req, provider.Chat, nil); err != nil {
		writeError(w, provider.Chat, 502, err.Error())
		return
	}
	res, err := p.Do(s.client, req)
	if err != nil {
		writeError(w, provider.Chat, 502, fmt.Sprintf("the music couldn't be fetched: %v", err))
		return
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		said, ok := provider.Unsaid(b)
		if !ok {
			said = vendorMessage(b)
		}
		writeError(w, provider.Chat, res.StatusCode, p.Name+": "+said)
		return
	}
	w.Header().Set("Content-Type", cmp.Or(res.Header.Get("Content-Type"), "audio/mpeg"))
	if res.ContentLength > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(res.ContentLength, 10))
	}
	w.WriteHeader(200)
	io.Copy(w, io.LimitReader(res.Body, maxMusicBytes))
}

package gateway

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/plugin"
	"github.com/yetone/magpie/internal/provider"
)

// A plugin's music model (modalities.output: ["music"]) stays out of the chat
// model list, while POST /v1/audio/music, GET /v1/audio/music/{id} and
// GET /v1/audio/music/{id}/content start, poll and stream it through the
// plugin's fetch on the exact account that started it, honoring gateway key
// account and model holds and recording the start in usage.
//
// In the same plugin, TTS (output: ["audio"]) and ASR (input: ["audio"],
// output: []) stay out of chat pickers yet resolve by bare model id on
// /v1/audio/speech and /v1/audio/transcriptions.
func TestPluginMakesMusicAndResolvesBareAudio(t *testing.T) {
	t.Setenv("FAKE_MUSIC", "1")
	var mu sync.Mutex
	var asked []string
	const jobID = "music-3.0::task-abc.1"
	pid := besideFake(t, "music-test", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		asked = append(asked, r.Method+" "+r.URL.EscapedPath()+" "+key)
		mu.Unlock()
		switch {
		case r.Method == "POST" && r.URL.Path == "/v1/audio/music":
			if !strings.Contains(string(b), `"model":"music-3.0"`) || !strings.Contains(string(b), `"lyrics":"[Verse]"`) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(400)
				io.WriteString(w, `{"error":{"message":"unexpected music body"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"`+jobID+`","object":"music","status":"queued","progress":0,"model":"music-3.0"}`)
		case r.Method == "GET" && r.URL.Path == "/v1/audio/music/"+jobID:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"`+jobID+`","object":"music","status":"completed","progress":100,"model":"music-3.0","duration":32.5}`)
		case r.Method == "GET" && r.URL.Path == "/v1/audio/music/"+jobID+"/content":
			w.Header().Set("Content-Type", "audio/mpeg")
			io.WriteString(w, "ID3\x04fake-music-mp3")
		case r.Method == "POST" && r.URL.Path == "/v1/audio/speech":
			if !strings.Contains(string(b), `"model":"speech-2.8-hd"`) {
				w.WriteHeader(400)
				return
			}
			w.Header().Set("Content-Type", "audio/mpeg")
			io.WriteString(w, "ID3\x04fake-speech-mp3")
		case r.Method == "POST" && r.URL.Path == "/v1/audio/transcriptions":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"text":"hello bare asr"}`)
		default:
			w.WriteHeader(404)
		}
	}))

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := plugin.APIKey(ctx, "music-test", 0, nil, "k2", plugin.NewAccount); err != nil {
		t.Fatal(err)
	}
	p, err := provider.Find(pid)
	if err != nil {
		t.Fatal(err)
	}

	// None of music-3.0, speech-2.8-hd, or fake-asr leaks into Available() (chat chips)
	for _, m := range p.Available() {
		if m.ID == "music-3.0" || m.ID == "speech-2.8-hd" || m.ID == "fake-asr" {
			t.Fatalf("%s leaked into Available() chat models", m.ID)
		}
	}
	if ms := Musicmakers(*p); len(ms) != 1 || ms[0].ID != "music-3.0" || ms[0].Provider != pid {
		t.Fatalf("Musicmakers %v, want [music-3.0]", ms)
	}
	if sp := p.PluginSpeakers(); len(sp) != 1 || sp[0].ID != "speech-2.8-hd" {
		t.Fatalf("PluginSpeakers %v, want [speech-2.8-hd]", sp)
	}
	if tr := p.PluginTranscribers(); len(tr) != 1 || tr[0].ID != "fake-asr" {
		t.Fatalf("PluginTranscribers %v, want [fake-asr]", tr)
	}

	accts := append([]provider.Provider{*p}, p.AlsoOn()...)
	if len(accts) != 2 {
		t.Fatalf("%d accounts, want 2", len(accts))
	}
	onSecond := pid + "/" + accts[1].AccountID()
	keys, secrets := newCaller(t, "OnSecond", "OnFirst", "OtherModels")
	for i, c := range []access.Change{
		{Key: keys[0].ID, Accounts: []string{onSecond}},
		{Key: keys[1].ID, Accounts: []string{pid + "/" + accts[0].AccountID()}},
		{Key: keys[2].ID, Models: []string{"elsewhere/*"}},
	} {
		if _, err := access.Update([]string{"accounts-key", "accounts-key", "models-key"}[i], c); err != nil {
			t.Fatal(err)
		}
	}

	h := New().Handler()

	// 1. Start music on second account using bare model id ("music-3.0")
	code, obj, raw := asKey(t, h, secrets[0], "POST", "/v1/audio/music", `{"model":"music-3.0","prompt":"upbeat jazz","lyrics":"[Verse]"}`)
	id, _ := obj["id"].(string)
	if code != 200 || !strings.HasPrefix(id, "music_"+pid+".") || obj["model"] != pid+"/music-3.0" {
		t.Fatalf("start: %d %s", code, raw)
	}

	// 2. Poll and fetch content: both must route back to the second account (k2)
	if code, obj, raw = asKey(t, h, "", "GET", "/v1/audio/music/"+id, ""); code != 200 || obj["status"] != "completed" || obj["model"] != pid+"/music-3.0" {
		t.Fatalf("poll: %d %s", code, raw)
	}
	if code, _, raw = asKey(t, h, secrets[0], "GET", "/v1/audio/music/"+id+"/content", ""); code != 200 || !strings.HasSuffix(string(raw), "fake-music-mp3") {
		t.Fatalf("content: %d %s", code, raw)
	}

	mu.Lock()
	got := slices.Clone(asked)
	mu.Unlock()
	if len(got) != 4 || !strings.HasPrefix(got[0], "POST /v1/audio/music ") || !strings.HasSuffix(got[3], "/content k2") {
		t.Fatalf("unexpected music calls: %v", got)
	}
	for _, a := range got {
		if !strings.HasSuffix(a, " k2") {
			t.Fatalf("routed to wrong account: %v", got)
		}
	}

	// 3. Key holds enforced on create, poll, and content
	if code, _, raw = asKey(t, h, secrets[1], "GET", "/v1/audio/music/"+id, ""); code != 403 {
		t.Fatalf("other-account key polled: %d %s", code, raw)
	}
	if code, _, raw = asKey(t, h, secrets[2], "GET", "/v1/audio/music/"+id, ""); code != 403 {
		t.Fatalf("other-model key polled: %d %s", code, raw)
	}
	if code, _, raw = asKey(t, h, secrets[2], "POST", "/v1/audio/music", `{"model":"`+pid+`/music-3.0","prompt":"jazz"}`); code != 403 {
		t.Fatalf("other-model key started: %d %s", code, raw)
	}
	if code, _, raw = asKey(t, h, "", "GET", "/v1/audio/music/not-a-music-id", ""); code != 404 {
		t.Fatalf("bad id: %d %s", code, raw)
	}

	// 4. Bare TTS model resolves on /v1/audio/speech
	if code, _, raw = asKey(t, h, "", "POST", "/v1/audio/speech", `{"model":"speech-2.8-hd","input":"hi"}`); code != 200 || string(raw) != "ID3\x04fake-speech-mp3" {
		t.Fatalf("bare speech: %d %s", code, raw)
	}

	// 5. Bare ASR model resolves on /v1/audio/transcriptions
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("model", "fake-asr")
	fw, _ := mw.CreateFormFile("file", "clip.mp3")
	fw.Write([]byte("ID3\x04clip"))
	mw.Close()
	req := httptest.NewRequest("POST", "/v1/audio/transcriptions", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "hello bare asr") {
		t.Fatalf("bare transcription: %d %s", rec.Code, rec.Body.String())
	}

	// 6. Music start recorded in usage ledger
	if rows := usageRows(t, "generate_content", 1); len(rows) != 1 || rows[0].Provider != pid || rows[0].Model != "music-3.0" || rows[0].Status != 200 {
		t.Fatalf("usage %+v", rows)
	}

	// 7. Validation guards: missing model, empty prompt/lyrics/audio, unknown model
	if code, _, raw = asKey(t, h, "", "POST", "/v1/audio/music", `{"prompt":"jazz"}`); code != 400 {
		t.Fatalf("missing model: %d %s", code, raw)
	}
	if code, _, raw = asKey(t, h, "", "POST", "/v1/audio/music", `{"model":"music-3.0"}`); code != 400 {
		t.Fatalf("empty prompt/lyrics: %d %s", code, raw)
	}
	if code, _, raw = asKey(t, h, "", "POST", "/v1/audio/music", `{"model":"no-such-music","prompt":"jazz"}`); code != 404 {
		t.Fatalf("unknown model: %d %s", code, raw)
	}
	if code, _, raw = asKey(t, h, "", "POST", "/v1/audio/music", `{"model":"`+pid+`/speech-2.8-hd","prompt":"jazz"}`); code != 400 {
		t.Fatalf("non-music model: %d %s", code, raw)
	}

	// 8. Multipart form upload with reference audio clip (music cover)
	var coverBody bytes.Buffer
	cmw := multipart.NewWriter(&coverBody)
	cmw.WriteField("model", "music-3.0")
	cmw.WriteField("lyrics", "[Verse]")
	cfw, _ := cmw.CreateFormFile("input_reference", "ref.mp3")
	cfw.Write([]byte("ID3\x04ref"))
	cmw.Close()
	creq := httptest.NewRequest("POST", "/v1/audio/music", &coverBody)
	creq.Header.Set("Content-Type", cmw.FormDataContentType())
	crec := httptest.NewRecorder()
	h.ServeHTTP(crec, creq)
	if crec.Code != 200 || !strings.Contains(crec.Body.String(), `"music_`+pid+`.`) {
		t.Fatalf("multipart music cover: %d %s", crec.Code, crec.Body.String())
	}
}

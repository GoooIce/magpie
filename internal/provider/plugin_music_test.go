package provider

import (
	"testing"

	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/plugin"
)

func TestPluginAudioAndMusicModelsStayOutOfChatAndResolveByKind(t *testing.T) {
	models := []plugin.Model{
		{ID: "chat-audio", Name: "Chat Audio", Inputs: []string{"text", "audio"}, InputsSaid: true, Outputs: []string{"text", "audio"}, OutputsSaid: true},
		{ID: "speech-2.8-hd", Name: "MiniMax Speech 2.8 HD", Inputs: []string{"text"}, InputsSaid: true, Outputs: []string{"audio"}, OutputsSaid: true},
		{ID: "minimax-asr", Name: "MiniMax ASR", Inputs: []string{"audio"}, InputsSaid: true, OutputsSaid: true},
		{ID: "volc-asr", Name: "Volc ASR", Inputs: []string{"audio"}, InputsSaid: true, Outputs: []string{"text"}, OutputsSaid: true},
		{ID: "music-3.0", Name: "Music 3.0", Inputs: []string{"text"}, InputsSaid: true, Outputs: []string{"music"}, OutputsSaid: true},
	}
	pp := plugin.Provider{ID: "audio-plugin", Name: "Audio Plugin", Models: models}
	p := Provider{ID: "audio-plugin", Name: "Audio Plugin", Account: &Account{Agent: "plugin", User: "audio-plugin", plugin: &pp}}

	// Speech and music models stay out of pluginCatalog (the chat picker)
	chat := map[string]bool{}
	for _, m := range pluginCatalog(pp) {
		chat[m.ID] = true
	}
	for _, hidden := range []string{"speech-2.8-hd", "minimax-asr", "music-3.0"} {
		if chat[hidden] {
			t.Errorf("%s leaked into pluginCatalog chat list", hidden)
		}
	}
	if !chat["chat-audio"] {
		t.Errorf("chat-audio dropped from pluginCatalog")
	}

	// Speakers: only pure TTS (output audio without text or music)
	sp := p.PlanRetrieval(catalog.ServesSpeech)
	if len(sp) != 1 || sp[0].ID != "speech-2.8-hd" || sp[0].Serves != catalog.ServesSpeech {
		t.Fatalf("PlanRetrieval(speech) = %+v, want [speech-2.8-hd]", sp)
	}

	// Transcribers: audio-only input (supports both output=[] and output=["text"]), excludes multimodal chat
	tr := p.PlanRetrieval(catalog.ServesTranscription)
	if len(tr) != 2 || tr[0].ID != "minimax-asr" || tr[1].ID != "volc-asr" {
		t.Fatalf("PlanRetrieval(transcription) = %+v, want [minimax-asr volc-asr]", tr)
	}

	// Musicmakers: output includes "music"
	mu := p.PluginMusicmakers()
	if len(mu) != 1 || mu[0].ID != "music-3.0" {
		t.Fatalf("PluginMusicmakers() = %+v, want [music-3.0]", mu)
	}
}

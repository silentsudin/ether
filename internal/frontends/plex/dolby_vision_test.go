package plex

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// These technical fields match a read-only native PMS metadata response;
// zero BL compatibility and false enhancement-layer flags are meaningful.
func TestDolbyVisionDecisionCarriesConfigurationRecord(t *testing.T) {
	for _, tc := range []struct {
		name            string
		profile, compat int
		decision        core.DecisionKind
	}{
		{"profile8 direct", 8, 1, core.DecisionDirectPlay},
		{"profile5 direct", 5, 0, core.DecisionDirectPlay},
		{"profile8 copy remux", 8, 1, core.DecisionRemux},
		{"transcoded output", 8, 1, core.DecisionTranscode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			f.playback.info.Streams = append([]core.StreamInfo(nil), sampleInfo.Streams...)
			f.playback.info.Streams[0] = core.StreamInfo{Index: 0, Type: "video", Codec: "hevc", Profile: "Main 10", Level: 156, BitDepth: 10, Width: 1920, Height: 804, ColorTransfer: "smpte2084", DolbyVision: true, DolbyVisionProfile: tc.profile, DolbyVisionLevel: 3, DolbyVisionCompatibilityID: tc.compat, DolbyVisionVersion: "1.0", DolbyVisionBLPresent: model.Ptr(true), DolbyVisionELPresent: model.Ptr(false), DolbyVisionRPUPresent: model.Ptr(true)}
			copyVideo := tc.decision != core.DecisionTranscode
			f.trans.decision = core.Decision{Kind: tc.decision, VideoCopy: copyVideo, AudioCopy: true, VideoCodec: "h264", Container: "mpegts", ToneMap: !copyVideo}
			mc := decodeJSON(t, f.get(t, "/video/:/transcode/universal/decision?path=/library/metadata/1000000000000550&directStream=1", jsonAccept...))
			md := mc["Metadata"].([]any)[0].(map[string]any)
			media := md["Media"].([]any)[0].(map[string]any)
			part := media["Part"].([]any)[0].(map[string]any)
			v := part["Stream"].([]any)[0].(map[string]any)
			want := map[string]any{"DOVIPresent": true, "DOVIProfile": float64(tc.profile), "DOVILevel": float64(3), "DOVIBLCompatID": float64(tc.compat), "DOVIVersion": "1.0", "DOVIBLPresent": true, "DOVIELPresent": false, "DOVIRPUPresent": true, "level": float64(156)}
			for key, value := range want {
				got, ok := v[key]
				if !copyVideo {
					if ok {
						t.Errorf("transcoded stream retained %s=%v", key, got)
					}
					continue
				}
				if !ok || !reflect.DeepEqual(got, value) {
					t.Errorf("%s=%v present=%v, want %v", key, got, ok, value)
				}
			}
		})
	}
}

func TestUnknownDolbyVisionRecordDoesNotInventLayerFlags(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	info := core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "hevc", DolbyVision: true}}}
	got := f.srv.buildStreams(fightClub.Key, info, selection{}, &ownerUser)[0]
	if got.DOVIPresent == nil || !*got.DOVIPresent {
		t.Fatal("codec-tag DV was lost")
	}
	if got.DOVIBLCompatID != nil || got.DOVIBLPresent != nil || got.DOVIELPresent != nil || got.DOVIRPUPresent != nil || got.DOVIVersion != "" {
		t.Fatalf("invented configuration from codec tag: %+v", got)
	}
}

func TestHDR10BaseDecisionKeepsCopyAndRemovesDVSignaling(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	info := core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{{Type: "video", Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, ColorTransfer: "smpte2084", DolbyVision: true, DolbyVisionProfile: 8, DolbyVisionLevel: 6, DolbyVisionCompatibilityID: 1, DolbyVisionVersion: "1.0", DolbyVisionBLPresent: model.Ptr(true), DolbyVisionELPresent: model.Ptr(false), DolbyVisionRPUPresent: model.Ptr(true)}}}
	ps := &core.PlaySession{Key: fightClub.Key, Info: info, Resolution: &core.Resolution{Release: core.Release{ID: "debrid-source", Protocol: core.ProtocolTorrent}}}
	dec := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, VideoCodec: "hevc", Container: "mkv", StripDolbyVision: true}
	p := playRequest{protocol: "hls", mde: true, opts: core.DecideOptions{DirectPlay: true, DirectStream: true}}
	mc := f.srv.decisionContainer(context.Background(), &Request{User: &ownerUser}, &fightClub, ps, dec, p)
	part := mc.Metadata[0].Media[0].Part[0]
	if part.Decision == "directplay" {
		t.Fatal("MDE disguised required base-layer remux as direct play")
	}
	v := part.Stream[0]
	if v.Decision != "copy" || v.Codec != "hevc" || v.Width != 3840 || v.Height != 2160 || v.BitDepth != 10 || v.ColorTrc != "smpte2084" {
		t.Fatalf("HDR10 base changed: %+v", v)
	}
	if v.DOVIPresent != nil || v.DOVIProfile != 0 || v.DOVILevel != 0 || v.DOVIBLCompatID != nil || v.DOVIBLPresent != nil || v.DOVIELPresent != nil || v.DOVIRPUPresent != nil || v.DOVIVersion != "" || strings.Contains(v.DisplayTitle, "DoVi") {
		t.Fatalf("output advertised removed DV data: %+v", v)
	}
}

func TestDolbyVisionConvertedTranscodeCarries81(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.playback.info.Streams = append([]core.StreamInfo(nil), sampleInfo.Streams...)
	f.playback.info.Streams[0] = core.StreamInfo{Index: 0, Type: "video", Codec: "hevc", Profile: "Main 10", BitDepth: 10, Width: 3840, Height: 2160, ColorTransfer: "smpte2084", ColorPrimaries: "bt2020", ColorSpace: "bt2020nc", DolbyVision: true, DolbyVisionProfile: 7, DolbyVisionLevel: 6, DolbyVisionCompatibilityID: 6, DolbyVisionVersion: "1.0", DolbyVisionBLPresent: model.Ptr(true), DolbyVisionELPresent: model.Ptr(true), DolbyVisionRPUPresent: model.Ptr(true)}
	f.trans.decision = core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, VideoCodec: "hevc", AudioCopy: true, Container: "mp4", ConvertDolbyVision: true, MaxHeight: 1080, AudioStream: 1, AudioCodec: "aac"}
	mc := decodeJSON(t, f.get(t, "/video/:/transcode/universal/decision?path=/library/metadata/1000000000000550&directStream=1", jsonAccept...))
	md := mc["Metadata"].([]any)[0].(map[string]any)
	media := md["Media"].([]any)[0].(map[string]any)
	part := media["Part"].([]any)[0].(map[string]any)
	v := part["Stream"].([]any)[0].(map[string]any)
	want := map[string]any{"DOVIPresent": true, "DOVIProfile": float64(8), "DOVILevel": float64(6), "DOVIBLCompatID": float64(1), "DOVIVersion": "1.0", "DOVIBLPresent": true, "DOVIELPresent": false, "DOVIRPUPresent": true, "codec": "hevc", "bitDepth": float64(10), "colorTrc": "smpte2084"}
	for key, value := range want {
		if got, ok := v[key]; !ok || !reflect.DeepEqual(got, value) {
			t.Errorf("%s=%v present=%v, want %v (stream=%v)", key, got, ok, value, v)
		}
	}
	if v["DOVIProfile"] == float64(7) || v["decision"] != "transcode" {
		t.Fatalf("converted transcode reported source profile or wrong decision: %v", v)
	}
}

func TestDolbyVisionConvertedRemuxCarries81(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.playback.info.Streams = append([]core.StreamInfo(nil), sampleInfo.Streams...)
	f.playback.info.Streams[0] = core.StreamInfo{Index: 0, Type: "video", Codec: "hevc", Profile: "Main 10", Level: 156, BitDepth: 10, Width: 3840, Height: 2160, ColorTransfer: "smpte2084", DolbyVision: true, DolbyVisionProfile: 7, DolbyVisionLevel: 6, DolbyVisionCompatibilityID: 6, DolbyVisionVersion: "1.0", DolbyVisionBLPresent: model.Ptr(true), DolbyVisionELPresent: model.Ptr(true), DolbyVisionRPUPresent: model.Ptr(true)}
	f.trans.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, VideoCodec: "hevc", AudioCopy: true, Container: "mp4", ConvertDolbyVision: true, AudioStream: 1, AudioCodec: "aac"}
	mc := decodeJSON(t, f.get(t, "/video/:/transcode/universal/decision?path=/library/metadata/1000000000000550&directStream=1", jsonAccept...))
	md := mc["Metadata"].([]any)[0].(map[string]any)
	media := md["Media"].([]any)[0].(map[string]any)
	part := media["Part"].([]any)[0].(map[string]any)
	v := part["Stream"].([]any)[0].(map[string]any)
	want := map[string]any{"DOVIPresent": true, "DOVIProfile": float64(8), "DOVILevel": float64(6), "DOVIBLCompatID": float64(1), "DOVIVersion": "1.0", "DOVIBLPresent": true, "DOVIELPresent": false, "DOVIRPUPresent": true, "decision": "copy"}
	for key, value := range want {
		if got, ok := v[key]; !ok || !reflect.DeepEqual(got, value) {
			t.Errorf("%s=%v present=%v, want %v", key, got, ok, value)
		}
	}
}

func TestPlexDOVIProfile84Declaration(t *testing.T) {
	c := core.ClientCaps{Product: "Plex", Platform: "tvOS", DolbyVision: true, DVProfiles: []int{5, 8}}
	applyLimitation(&c, map[string]string{"scope": "videoCodec", "scopeName": "*", "name": "video.DOVIProfile", "type": "match", "value": "8.4", "protocol": "hls"})
	if !c.DV84Declared || c.DV81Declared || !c.DolbyVision {
		t.Fatalf("match 8.4 caps = DV81:%v DV84:%v DV:%v", c.DV81Declared, c.DV84Declared, c.DolbyVision)
	}
	applyLimitation(&c, map[string]string{"scope": "videoCodec", "scopeName": "*", "name": "video.DOVIProfile", "type": "notMatch", "value": "8.4", "protocol": "hls"})
	if c.DV84Declared || !c.DolbyVision {
		t.Fatalf("notMatch 8.4 caps = DV84:%v DV:%v", c.DV84Declared, c.DolbyVision)
	}
	applyLimitation(&c, map[string]string{"scope": "videoCodec", "scopeName": "*", "name": "video.DOVIProfile", "type": "match", "value": "8.1", "protocol": "hls"})
	applyLimitation(&c, map[string]string{"scope": "videoCodec", "scopeName": "*", "name": "video.DOVIProfile", "type": "notMatch", "value": "*", "protocol": "hls"})
	if c.DV81Declared || c.DV84Declared || c.DolbyVision {
		t.Fatalf("notMatch * caps = DV81:%v DV84:%v DV:%v", c.DV81Declared, c.DV84Declared, c.DolbyVision)
	}
	// A DASH plan uses the same player capability limitation; declaring 8.1
	// or 8.4 for DASH must not be discarded by the HLS-only protocol check.
	dash := core.ClientCaps{Product: "Plex", Platform: "Android", DolbyVision: true, DVProfiles: []int{5, 8}}
	applyLimitation(&dash, map[string]string{"scope": "videoCodec", "scopeName": "*", "name": "video.DOVIProfile", "type": "match", "value": "8.1", "protocol": "dash"})
	applyLimitation(&dash, map[string]string{"scope": "videoCodec", "scopeName": "*", "name": "video.DOVIProfile", "type": "match", "value": "8.4", "protocol": "dash"})
	if !dash.DV81Declared || !dash.DV84Declared || !dash.DolbyVision {
		t.Fatalf("DASH match 8.1/8.4 caps = DV81:%v DV84:%v DV:%v", dash.DV81Declared, dash.DV84Declared, dash.DolbyVision)
	}
}

func TestDolbyVisionRetainedTranscodeCarries84(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.playback.info.Streams = append([]core.StreamInfo(nil), sampleInfo.Streams...)
	f.playback.info.Streams[0] = core.StreamInfo{Index: 0, Type: "video", Codec: "hevc", Profile: "Main 10", BitDepth: 10, Width: 1920, Height: 1080, ColorTransfer: "arib-std-b67", ColorPrimaries: "bt2020", ColorSpace: "bt2020nc", DolbyVision: true, DolbyVisionProfile: 8, DolbyVisionLevel: 3, DolbyVisionCompatibilityID: 4, DolbyVisionVersion: "1.0", DolbyVisionBLPresent: model.Ptr(true), DolbyVisionELPresent: model.Ptr(false), DolbyVisionRPUPresent: model.Ptr(true)}
	f.trans.decision = core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, VideoCodec: "hevc", AudioCopy: true, Container: "mp4", ConvertDolbyVision: true, MaxHeight: 1080, AudioStream: 1, AudioCodec: "aac"}
	mc := decodeJSON(t, f.get(t, "/video/:/transcode/universal/decision?path=/library/metadata/1000000000000550&directStream=1", jsonAccept...))
	md := mc["Metadata"].([]any)[0].(map[string]any)
	media := md["Media"].([]any)[0].(map[string]any)
	part := media["Part"].([]any)[0].(map[string]any)
	v := part["Stream"].([]any)[0].(map[string]any)
	want := map[string]any{"DOVIPresent": true, "DOVIProfile": float64(8), "DOVILevel": float64(3), "DOVIBLCompatID": float64(4), "DOVIVersion": "1.0", "DOVIBLPresent": true, "DOVIELPresent": false, "DOVIRPUPresent": true, "codec": "hevc", "bitDepth": float64(10), "colorTrc": "arib-std-b67"}
	for key, value := range want {
		if got, ok := v[key]; !ok || !reflect.DeepEqual(got, value) {
			t.Errorf("%s=%v present=%v, want %v (stream=%v)", key, got, ok, value, v)
		}
	}
}

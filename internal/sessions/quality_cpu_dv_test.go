package sessions

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type cpuDVQualityTranscoder struct{ qualityTranscoder }

func (*cpuDVQualityTranscoder) QualitySupport() transcode.QualitySupport {
	return transcode.QualitySupport{ToneMap: true, SoftwareHEVC: true, DolbyVisionConversion: true}
}

// CPU-only Vela quality planning: no hardware HEVC encoder, but libx265 and
// dovi_tool are available. The forced-transcode menu must still carry the
// converted HEVC/HDR10 DV8.1 rungs instead of only SDR H.264.
func TestQualityPlanCPUOnlyDolbyVision81(t *testing.T) {
	yes := true
	info := core.MediaInfo{
		Container: "mkv", Duration: time.Hour, BitrateKbps: 80000,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Profile: "Main 10", BitDepth: 10, Width: 3840, Height: 2160, ColorTransfer: "smpte2084", DolbyVision: true, DolbyVisionProfile: 7, DolbyVisionLevel: 6, DolbyVisionCompatibilityID: 6, DolbyVisionConfigurationPresent: &yes, DolbyVisionBLPresent: &yes, DolbyVisionRPUPresent: &yes},
			{Index: 1, Type: "audio", Codec: "eac3", Channels: 6},
		},
	}
	playback := &fakePlayback{sessions: map[string]*core.PlaySession{"source": {ID: "source", Info: info}}}
	b := &Broker{deps: BrokerDeps{
		Playback:   playback,
		Transcoder: &cpuDVQualityTranscoder{},
		Now:        time.Now,
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: k}, nil
		},
	}}
	caps := core.ClientCaps{
		Product: "Vela", Platform: "iOS", HDR10: true, DolbyVision: true,
		DVProfiles: []int{5, 8}, DV81Declared: true, HLSContainers: []string{"fmp4"},
		VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac", "ac3", "eac3"},
		Containers: []string{"mp4"}, HDRFormats: []string{"hdr10", "hlg", "dv"},
	}
	base := core.Decision{Kind: core.DecisionRemux, Container: transcode.ContainerFMP4, VideoCopy: true, AudioCopy: true, AudioStream: 1, ConvertDolbyVision: true}
	s := &brokerSession{
		public: frontend.Session{Protocol: "vela", ViewerID: 1, Item: core.MovieKey(1)}, playID: "source",
		caps: caps, opts: core.DecideOptions{DirectStream: true, AudioStream: 1, SubtitleStream: -1}, decision: base,
	}
	variants, limits, err := b.qualityPlan(context.Background(), s, &core.Viewer{ID: 1})
	if err != nil {
		t.Fatal(err)
	}
	converted, sdr := 0, 0
	for _, q := range variants {
		if q.Rung.DynamicRange == "dv" {
			converted++
			if !q.Decision.ConvertDolbyVision || q.Decision.VideoCodec != "hevc" || q.Decision.ToneMap || q.Rung.SupplementalCodecs != "dvh1.08.06/db1p" {
				t.Fatalf("planned CPU converted rung = %+v", q)
			}
		} else if q.Rung.DynamicRange == "sdr" {
			sdr++
		}
	}
	if converted == 0 || sdr == 0 {
		t.Fatalf("CPU qualityPlan converted=%d sdr=%d limits=%+v variants=%+v", converted, sdr, limits, variants)
	}
}

//go:build transcodechaos

package transcode

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

// Opt-in media contract check for issue #183: a forced transcode of a Dolby
// Vision profile 7 HDR10-base remux must deliver HEVC with converted profile
// 8.1 RPUs, an hvc1+dvvC init and matching HLS signalling. No test downloads
// media; CHAOS_DV7 names a local DV7 fixture (e.g. FATE's dovi-p7-hvce.mkv,
// also used by tools/capability-matrix/import-dolby-vision-7.sh).
//
//	CHAOS_DV7=/path/to/dovi-p7-hvce.mkv go test -tags transcodechaos -run DV7 ./internal/transcode
func TestTranscodeChaosDV7ForcedTranscodeConversion(t *testing.T) {
	input := os.Getenv("CHAOS_DV7")
	if input == "" {
		t.Skip("set CHAOS_DV7 to a local Dolby Vision profile 7 fixture")
	}
	e := newRealEnv(t)
	ctx := context.Background()
	data, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	e.writeTemp(t, "source.mkv", data)
	dovi := e.m.hardware().doviTool
	if dovi == "" {
		t.Skip("dovi_tool is not available to the transcoder")
	}
	info, err := e.m.Probe(ctx, e.url("source.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	v := info.Video()
	if v == nil || !v.DolbyVision || v.DolbyVisionProfile != 7 || v.DolbyVisionCompatibilityID != 6 || v.DolbyVisionLevel <= 0 {
		t.Skipf("fixture is not a Dolby Vision 7 HDR10 remux: %+v", v)
	}
	if info.Duration < 4*time.Second {
		t.Skipf("fixture must be at least 4s to check a second segment")
	}

	// Vela's Apple declaration sent with HDR10 and DV display modes; the host
	// prefills the iOS registry profiles [5, 8] while DV81Declared records the
	// explicit "8.1" entry.
	vela := core.ClientCaps{
		Product: "Vela", Platform: "iOS", MaxHeight: 2160, HDR10: true, DolbyVision: true,
		DVProfiles: []int{5, 8}, DV81Declared: true, HLSContainers: []string{"fmp4"},
		VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac", "ac3", "eac3"},
		Containers: []string{"mp4"}, HDRFormats: []string{"hdr10", "hlg", "dv"},
	}
	opts := allow()
	opts.DirectPlay = false
	opts.Protocol = core.ProtocolHLS

	t.Run("copy-remux", func(t *testing.T) {
		d := e.m.Decide(*info, vela, opts)
		if d.Kind != core.DecisionRemux || !d.VideoCopy || !d.ConvertDolbyVision || d.StripDolbyVision {
			t.Fatalf("copy conversion decision = %+v", d)
		}
		hs, err := e.m.StartHLS(ctx, core.HLSRequest{SessionID: "chaos-dv7-copy", InputURL: e.url("source.mkv"), Info: *info, Decision: d, Protocol: core.ProtocolHLS, SegmentDuration: 2 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer hs.Close()
		init := fetch(t, hs, InitSegment)
		if bytes.Contains(init, []byte("hvcE")) || bytes.Contains(init, []byte("dvcC")) {
			t.Fatalf("copy-converted init still carries EL/profile-7 boxes: hvcE=%v dvcC=%v", bytes.Contains(init, []byte("hvcE")), bytes.Contains(init, []byte("dvcC")))
		}
		dv7ChaosVerify(t, e, info, dovi, init, fetch(t, hs, 0), "top=276, bottom=276")
	})

	t.Run("forced-transcode", func(t *testing.T) {
		forced := opts
		forced.DirectStream = false
		d := e.m.Decide(*info, vela, forced)
		if !d.ConvertDolbyVision || d.VideoCodec != "hevc" || d.ToneMap || d.Container != ContainerFMP4 {
			t.Skipf("no HEVC HDR encoder (hardware or libx265) for converted transcode; decision = %+v", d)
		}
		if attrs := HLSVariantAttributes(*info, d); !strings.Contains(attrs, `SUPPLEMENTAL-CODECS="dvh1.08.`) || !strings.Contains(attrs, ",VIDEO-RANGE=PQ") {
			t.Fatalf("master attributes = %s", attrs)
		}
		hs, err := e.m.StartHLS(ctx, core.HLSRequest{SessionID: "chaos-dv7-enc", InputURL: e.url("source.mkv"), Info: *info, Decision: d, Protocol: core.ProtocolHLS, SegmentDuration: 2 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer hs.Close()
		init := fetch(t, hs, InitSegment)
		dv7ChaosVerify(t, e, info, dovi, init, fetch(t, hs, 0), "")
		dv7ChaosVerify(t, e, info, dovi, init, fetch(t, hs, 1), "")
	})

	t.Run("quality-rung", func(t *testing.T) {
		qs := e.m.QualitySupport()
		if !qs.HEVC && !qs.SoftwareHEVC {
			t.Skip("explicit Vela quality rungs need a hardware HEVC encoder or libx265 for HDR")
		}
		base := e.m.Decide(*info, vela, opts)
		if !base.ConvertDolbyVision || !base.VideoCopy {
			t.Fatalf("quality base decision = %+v", base)
		}
		variants, limits := VelaQualityVariants(*info, base, vela, 0, 0, 0, qs)
		var chosen core.QualityVariant
		for _, q := range variants {
			if q.Decision.ConvertDolbyVision && q.Rung.SupplementalCodecs != "" && q.Rung.Height == 1080 {
				chosen = q
				break
			}
		}
		if chosen.Rung.ID == "" {
			// 1080p may be skipped for a shorter test fixture; take any converted rung.
			for _, q := range variants {
				if q.Decision.ConvertDolbyVision && q.Rung.SupplementalCodecs != "" {
					chosen = q
					break
				}
			}
		}
		if chosen.Rung.ID == "" {
			t.Fatalf("no converted quality rung: %+v", limits)
		}
		hs, err := e.m.StartHLS(ctx, core.HLSRequest{
			SessionID: "chaos-dv7-q", InputURL: e.url("source.mkv"), Info: *info, Decision: base,
			Protocol: core.ProtocolHLS, SegmentDuration: 2 * time.Second,
			Continuous: true, LazyStart: true, QualityRungs: true,
			QualityRungIDs: []string{chosen.Rung.ID}, QualityVariants: []core.QualityVariant{chosen},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer hs.Close()
		s := hs.(*Session)
		var rung core.HLSRung
		found := false
		for _, r := range s.Rungs() {
			if r.ID == chosen.Rung.ID {
				rung, found = r, true
			}
		}
		if !found || rung.DynamicRange != "dv" || rung.SupplementalCodecs == "" {
			t.Fatalf("session rung = %+v (found=%v), all=%+v", rung, found, s.Rungs())
		}
		if err := s.PrepareRung(ctx, chosen.Rung.ID, 0); err != nil {
			t.Fatalf("PrepareRung: %v", err)
		}
		fetchRung := func(n int) []byte {
			w := httptest.NewRecorder()
			s.ServeRungSegment(w, mediaRequest(s, httptest.NewRequest(http.MethodGet, "/", nil), n), chosen.Rung.ID, n)
			if w.Code != 200 {
				t.Fatalf("rung segment %d: HTTP %d %s", n, w.Code, w.Body.String())
			}
			return w.Body.Bytes()
		}
		// A 4K source scaled to the chosen height halves its L5 letterbox bars.
		wantL5 := ""
		if v.Height == 2160 && chosen.Rung.Height == 1080 {
			wantL5 = "top=138, bottom=138"
		}
		dv7ChaosVerify(t, e, info, dovi, fetchRung(InitSegment), fetchRung(0), wantL5)
	})
}

func dv7ChaosCommand(t *testing.T, e *realEnv, bin string, args ...string) []byte {
	t.Helper()
	b, err := mediaproc.CommandContext(t.Context(), 2*time.Minute, bin, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", bin, err, b)
	}
	return b
}

func dv7ChaosVerify(t *testing.T, e *realEnv, info *core.MediaInfo, dovi string, init, segment []byte, wantL5 string) {
	t.Helper()
	dvChaosVerify(t, e, info, dovi, init, segment, 1, "smpte2084", wantL5)
}

func dvChaosVerify(t *testing.T, e *realEnv, info *core.MediaInfo, dovi string, init, segment []byte, compat int, transfer, wantL5 string) {
	t.Helper()
	v := info.Video()
	if v == nil {
		t.Fatal("fixture has no video")
	}
	if !bytes.Contains(init, []byte("dvvC")) || !bytes.Contains(init, []byte("dby1")) {
		t.Fatal("init segment lacks the DV8.1 dvvC or dby1 brand")
	}
	if bytes.Contains(init, []byte("hvcE")) || bytes.Contains(init, []byte("dvcC")) {
		t.Fatalf("init still carries EL or profile 7 configuration: hvcE=%v dvcC=%v", bytes.Contains(init, []byte("hvcE")), bytes.Contains(init, []byte("dvcC")))
	}
	combined := e.writeTemp(t, "combined.mp4", append(append([]byte{}, init...), segment...))
	probe := dv7ChaosCommand(t, e, e.ffprobe, "-v", "error", "-show_streams", "-of", "json", combined)
	got, err := ParseProbe(probe)
	if err != nil {
		t.Fatal(err)
	}
	gv := got.Video()
	if gv == nil || !gv.DolbyVision || gv.DolbyVisionProfile != 8 || gv.DolbyVisionCompatibilityID != compat || gv.DolbyVisionLevel != v.DolbyVisionLevel || gv.CodecTag != "hvc1" || gv.ColorTransfer != transfer {
		t.Fatalf("delivered video = %+v (want profile 8 compat %d, transfer %s)\n%s", gv, compat, transfer, probe)
	}
	// Inspect the elementary stream: no profile 7 RPUs or EL NALs remain.
	raw := e.writeTemp(t, "out.hevc", nil)
	dv7ChaosCommand(t, e, e.ffmpeg, "-v", "error", "-y", "-i", combined, "-map", "0:v:0", "-c:v", "copy", "-bsf:v", "hevc_mp4toannexb", "-f", "hevc", raw)
	b, err := os.ReadFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	rpus, els := 0, 0
	for i := 0; i+4 < len(b); i++ {
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 {
			switch (b[i+3] >> 1) & 63 {
			case 62:
				rpus++
			case 63:
				els++
			}
		}
	}
	if rpus == 0 || els != 0 {
		t.Fatalf("NAL counts: RPU=%d EL=%d (want RPU>0, EL=0)", rpus, els)
	}
	rpuFile := e.writeTemp(t, "out.rpu", nil)
	dv7ChaosCommand(t, e, dovi, "-m", "2", "extract-rpu", raw, "-o", rpuFile)
	doviInfo := string(dv7ChaosCommand(t, e, dovi, "info", "-i", rpuFile, "-s"))
	if !strings.Contains(doviInfo, "Profile: 8") || !strings.Contains(doviInfo, "Frames: ") {
		t.Fatalf("converted RPU info:\n%s", doviInfo)
	}
	if wantL5 != "" && !strings.Contains(doviInfo, wantL5) {
		t.Fatalf("converted RPU lacks %s:\n%s", wantL5, doviInfo)
	}
	t.Logf("delivered DV8 (compat %d): %s", compat, strings.TrimSpace(strings.Split(doviInfo, "\n")[0]))
}

// TestTranscodeChaosDV7CPUOnly exercises the libx265 route on a host with no
// hardware HEVC encoder: Decide must choose HEVC/HDR10 with conversion, and
// the Vela quality menu must offer converted rungs instead of SDR H.264 only.
func TestTranscodeChaosDV7CPUOnly(t *testing.T) {
	input := os.Getenv("CHAOS_DV7")
	if input == "" {
		t.Skip("set CHAOS_DV7 to a local Dolby Vision profile 7 fixture")
	}
	e := newRealEnv(t, WithoutHWDetection())
	ctx := context.Background()
	data, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	e.writeTemp(t, "source.mkv", data)
	dovi := e.m.hardware().doviTool
	if dovi == "" {
		t.Skip("dovi_tool is not available to the transcoder")
	}
	if !e.m.hardware().feat.hasEncoder("libx265") {
		t.Skip("libx265 is not available in this ffmpeg build")
	}
	pol := e.m.policyFor(e.m.hardware())
	if !pol.HEVCSoftware || !pol.DolbyVisionConversion || pol.HEVCEncoder {
		t.Fatalf("CPU-only policy = %+v (want libx265 + dovi_tool, no hardware HEVC)", pol)
	}
	info, err := e.m.Probe(ctx, e.url("source.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	v := info.Video()
	if v == nil || !v.DolbyVision || v.DolbyVisionProfile != 7 || v.DolbyVisionCompatibilityID != 6 || v.DolbyVisionLevel <= 0 {
		t.Skipf("fixture is not a Dolby Vision 7 HDR10 remux: %+v", v)
	}
	if info.Duration < 4*time.Second {
		t.Skipf("fixture must be at least 4s to check a second segment")
	}
	vela := core.ClientCaps{
		Product: "Vela", Platform: "iOS", MaxHeight: 2160, HDR10: true, DolbyVision: true,
		DVProfiles: []int{5, 8}, DV81Declared: true, HLSContainers: []string{"fmp4"},
		VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac", "ac3", "eac3"},
		Containers: []string{"mp4"}, HDRFormats: []string{"hdr10", "hlg", "dv"},
	}
	opts := allow()
	opts.Protocol = core.ProtocolHLS
	opts.DirectStream = false
	opts.DirectPlay = false

	t.Run("forced-encode", func(t *testing.T) {
		d := e.m.Decide(*info, vela, opts)
		if d.Kind != core.DecisionTranscode || d.VideoCopy || d.VideoCodec != "hevc" || d.ToneMap || !d.ConvertDolbyVision || d.Container != ContainerFMP4 {
			t.Fatalf("CPU forced transcode decision = %+v", d)
		}
		if err := e.m.AdmitDecision(*info, d); err != nil {
			t.Fatalf("CPU forced transcode admission: %v", err)
		}
		if attrs := HLSVariantAttributes(*info, d); !strings.Contains(attrs, `SUPPLEMENTAL-CODECS="dvh1.08.`) || !strings.Contains(attrs, ",VIDEO-RANGE=PQ") {
			t.Fatalf("CPU master attributes = %s", attrs)
		}
		hs, err := e.m.StartHLS(ctx, core.HLSRequest{SessionID: "chaos-dv7-cpu", InputURL: e.url("source.mkv"), Info: *info, Decision: d, Protocol: core.ProtocolHLS, SegmentDuration: 2 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer hs.Close()
		init := fetch(t, hs, InitSegment)
		dv7ChaosVerify(t, e, info, dovi, init, fetch(t, hs, 0), "")
		dv7ChaosVerify(t, e, info, dovi, init, fetch(t, hs, 1), "")
	})

	t.Run("forced-encode-seek", func(t *testing.T) {
		// A resume/seek starts both the libx265 encoder and the sidecar at
		// StartOffset; converted RPUs must still align with the encoded PTS.
		d := e.m.Decide(*info, vela, opts)
		if !d.ConvertDolbyVision || d.VideoCodec != "hevc" || d.ToneMap {
			t.Fatalf("CPU seek decision = %+v", d)
		}
		hs, err := e.m.StartHLS(ctx, core.HLSRequest{SessionID: "chaos-dv7-cpu-seek", InputURL: e.url("source.mkv"), Info: *info, Decision: d, Protocol: core.ProtocolHLS, SegmentDuration: 2 * time.Second, StartOffset: 2 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer hs.Close()
		init := fetch(t, hs, InitSegment)
		dv7ChaosVerify(t, e, info, dovi, init, fetch(t, hs, 0), "")
	})

	t.Run("quality-rung", func(t *testing.T) {
		baseOpts := opts
		baseOpts.DirectStream = true
		base := e.m.Decide(*info, vela, baseOpts)
		if base.Kind != core.DecisionRemux || !base.VideoCopy || !base.ConvertDolbyVision {
			t.Fatalf("CPU quality base decision = %+v", base)
		}
		support := e.m.QualitySupport()
		if support.HEVC || !support.SoftwareHEVC || !support.DolbyVisionConversion {
			t.Fatalf("CPU QualitySupport = %+v (want SoftwareHEVC + conversion, no hardware HEVC)", support)
		}
		variants, limits := VelaQualityVariants(*info, base, vela, 0, 0, 0, support)
		var chosen core.QualityVariant
		// 1080p is the common forced-transcode choice; 720p is the fallback.
		for _, wantH := range []int{1080, 720} {
			for _, q := range variants {
				if q.Decision.ConvertDolbyVision && q.Rung.SupplementalCodecs != "" && q.Rung.Height == wantH {
					chosen = q
					break
				}
			}
			if chosen.Rung.ID != "" {
				break
			}
		}
		if chosen.Rung.ID == "" {
			t.Fatalf("no converted CPU quality rung: %+v", limits)
		}
		if chosen.Decision.VideoCodec != "hevc" || chosen.Decision.ToneMap || chosen.Rung.DynamicRange != "dv" || chosen.Rung.Codec != "hevc" {
			t.Fatalf("CPU converted rung = %+v", chosen)
		}
		if err := e.m.AdmitDecision(*info, chosen.Decision); err != nil {
			t.Fatalf("CPU converted rung admission: %v", err)
		}
		hs, err := e.m.StartHLS(ctx, core.HLSRequest{
			SessionID: "chaos-dv7-cpu-q", InputURL: e.url("source.mkv"), Info: *info, Decision: base,
			Protocol: core.ProtocolHLS, SegmentDuration: 2 * time.Second,
			Continuous: true, LazyStart: true, QualityRungs: true,
			QualityRungIDs: []string{chosen.Rung.ID}, QualityVariants: []core.QualityVariant{chosen},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer hs.Close()
		s := hs.(*Session)
		found := false
		for _, r := range s.Rungs() {
			if r.ID == chosen.Rung.ID {
				found = r.DynamicRange == "dv" && r.SupplementalCodecs != "" && r.Codec == "hevc"
			}
		}
		if !found {
			t.Fatalf("CPU session rung not converted: all=%+v", s.Rungs())
		}
		if err := s.PrepareRung(ctx, chosen.Rung.ID, 0); err != nil {
			t.Fatalf("PrepareRung: %v", err)
		}
		fetchRung := func(n int) []byte {
			w := httptest.NewRecorder()
			s.ServeRungSegment(w, mediaRequest(s, httptest.NewRequest(http.MethodGet, "/", nil), n), chosen.Rung.ID, n)
			if w.Code != 200 {
				t.Fatalf("rung segment %d: HTTP %d %s", n, w.Code, w.Body.String())
			}
			return w.Body.Bytes()
		}
		wantL5 := ""
		switch {
		case v.Height == 2160 && chosen.Rung.Height == 1080:
			wantL5 = "top=138, bottom=138"
		case v.Height == 2160 && chosen.Rung.Height == 720:
			wantL5 = "top=92, bottom=92"
		}
		dv7ChaosVerify(t, e, info, dovi, fetchRung(InitSegment), fetchRung(0), wantL5)
	})
}

// TestTranscodeChaosDV8Retention exercises existing DV8.1 (HDR10 base) and
// DV8.4 (HLG base) sources through a forced libx265 encode. Unlike profile 7,
// no profile conversion is needed: the source RPUs are retained and attached
// to the new pictures, and the output keeps the matching compatibility ID and
// base-layer transfer.
//
//	CHAOS_DV81=/path/to/dv81.mp4 CHAOS_DV84=/path/to/dv84.mp4 \
//	  go test -tags transcodechaos -run TestTranscodeChaosDV8Retention -v ./internal/transcode
func TestTranscodeChaosDV8Retention(t *testing.T) {
	for _, tc := range []struct {
		name, env  string
		compat     int
		transfer   string
		brand      string
		videoRange string
	}{
		{"DV8.1", "CHAOS_DV81", 1, "smpte2084", "db1p", "PQ"},
		{"DV8.4", "CHAOS_DV84", 4, "arib-std-b67", "db4h", "HLG"},
	} {
		input := os.Getenv(tc.env)
		if input == "" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			e := newRealEnv(t, WithoutHWDetection())
			ctx := context.Background()
			if !e.m.hardware().feat.hasEncoder("libx265") {
				t.Skip("libx265 is not available in this ffmpeg build")
			}
			dovi := e.m.hardware().doviTool
			if dovi == "" {
				t.Skip("dovi_tool is not available to the transcoder")
			}
			data, err := os.ReadFile(input)
			if err != nil {
				t.Fatal(err)
			}
			e.writeTemp(t, "source-"+tc.name+".mp4", data)
			info, err := e.m.Probe(ctx, e.url("source-"+tc.name+".mp4"))
			if err != nil {
				t.Fatal(err)
			}
			v := info.Video()
			if v == nil || !v.DolbyVision || v.DolbyVisionProfile != 8 || v.DolbyVisionCompatibilityID != tc.compat || v.ColorTransfer != tc.transfer {
				t.Skipf("fixture is not DV profile 8 compat %d (%s): %+v", tc.compat, tc.transfer, v)
			}
			if info.Duration < 4*time.Second {
				t.Skipf("fixture must be at least 4s to check a second segment")
			}
			vela := core.ClientCaps{
				Product: "Vela", Platform: "iOS", MaxHeight: 2160, HDR10: true, DolbyVision: true,
				DVProfiles: []int{5, 8}, DV81Declared: true, DV84Declared: true, HLSContainers: []string{"fmp4"},
				VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac", "ac3", "eac3"},
				Containers: []string{"mp4"}, HDRFormats: []string{"hdr10", "hlg", "dv"},
			}
			opts := allow()
			opts.Protocol = core.ProtocolHLS
			opts.DirectPlay, opts.DirectStream = false, false
			d := e.m.Decide(*info, vela, opts)
			if d.Kind != core.DecisionTranscode || d.VideoCopy || d.VideoCodec != "hevc" || d.ToneMap || !d.ConvertDolbyVision || d.Container != ContainerFMP4 {
				t.Fatalf("CPU forced transcode decision = %+v", d)
			}
			if err := e.m.AdmitDecision(*info, d); err != nil {
				t.Fatalf("admission: %v", err)
			}
			// The encode keeps the source base-layer transfer and advertises the
			// matching profile 8 variant.
			attrs := HLSVariantAttributes(*info, d)
			if !strings.Contains(attrs, `SUPPLEMENTAL-CODECS="dvh1.08.`+fmt.Sprintf("%02d", v.DolbyVisionLevel)+`/`+tc.brand+`"`) ||
				!strings.Contains(attrs, ",VIDEO-RANGE="+tc.videoRange) {
				t.Fatalf("master attributes = %s", attrs)
			}
			hs, err := e.m.StartHLS(ctx, core.HLSRequest{SessionID: "chaos-dv8-" + tc.name, InputURL: e.url("source-" + tc.name + ".mp4"), Info: *info, Decision: d, Protocol: core.ProtocolHLS, SegmentDuration: 2 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer hs.Close()
			init := fetch(t, hs, InitSegment)
			segments := segmentCount(info.Duration, 2*time.Second)
			if segments < 1 {
				segments = 1
			}
			for seg := 0; seg < segments; seg++ {
				dvChaosVerify(t, e, info, dovi, init, fetch(t, hs, seg), tc.compat, tc.transfer, "")
			}

			// A resume/seek starts the encoder and sidecar at StartOffset; the
			// retained RPUs must still align with the encoded pictures.
			seekHS, err := e.m.StartHLS(ctx, core.HLSRequest{SessionID: "chaos-dv8-seek-" + tc.name, InputURL: e.url("source-" + tc.name + ".mp4"), Info: *info, Decision: d, Protocol: core.ProtocolHLS, SegmentDuration: 2 * time.Second, StartOffset: 2 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer seekHS.Close()
			seekInit := fetch(t, seekHS, InitSegment)
			dvChaosVerify(t, e, info, dovi, seekInit, fetch(t, seekHS, 0), tc.compat, tc.transfer, "")
		})
	}
}

// dvDASHVerify checks the DASH MPD's Dolby Vision signalling and the delivered
// initialization/media bytes of representation 0.
func dvDASHVerify(t *testing.T, e *realEnv, info *core.MediaInfo, dovi string, ds core.DASHSession, compat int, transfer, brand string, level int) {
	t.Helper()
	rec := httptest.NewRecorder()
	ds.ServeManifest(rec, httptest.NewRequest(http.MethodGet, "/start.mpd", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DASH MPD: %d %s", rec.Code, rec.Body.String())
	}
	mpd := rec.Body.String()
	// The DV namespace and scte214 attributes must still leave a well-formed
	// MPD; players parse the manifest before reading any representation.
	var doc mpdDoc
	if err := xml.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("DASH DV MPD XML: %v\n%s", err, mpd)
	}
	supp := fmt.Sprintf(`scte214:supplementalCodecs="dvh1.08.%02d"`, level)
	if !strings.Contains(mpd, `xmlns:scte214="urn:scte:dash:scte214-extensions"`) ||
		!strings.Contains(mpd, supp) || !strings.Contains(mpd, `scte214:supplementalProfiles="`+brand+`"`) {
		t.Fatalf("DASH MPD lacks Dolby Vision signalling (%s/%s):\n%s", supp, brand, mpd)
	}
	wantTransfer := `schemeIdUri="urn:mpeg:mpegB:cicp:TransferCharacteristics" value="16"`
	if transfer == "arib-std-b67" {
		wantTransfer = `schemeIdUri="urn:mpeg:mpegB:cicp:TransferCharacteristics" value="18"`
	}
	if !strings.Contains(mpd, wantTransfer) {
		t.Fatalf("DASH MPD lacks %s:\n%s", wantTransfer, mpd)
	}
	init := dashGet(t, ds, 0, InitSegment)
	segments := segmentCount(info.Duration, 2*time.Second)
	if segments < 1 {
		segments = 1
	}
	for seg := 0; seg < segments; seg++ {
		dvChaosVerify(t, e, info, dovi, init, dashGet(t, ds, 0, seg), compat, transfer, "")
	}
}

// TestTranscodeChaosDASHDVRetention exercises Dolby Vision conversion and
// retention through DASH: DV7 copy and CPU-encode conversion, plus DV8.1 and
// DV8.4 retention, checking both MPD signalling and every delivered segment.
func TestTranscodeChaosDASHDVRetention(t *testing.T) {
	vela := func() core.ClientCaps {
		return core.ClientCaps{
			Product: "Vela", Platform: "iOS", MaxHeight: 2160, HDR10: true, DolbyVision: true,
			DVProfiles: []int{5, 8}, DV81Declared: true, DV84Declared: true, HLSContainers: []string{"fmp4"},
			VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac", "ac3", "eac3"},
			Containers: []string{"mp4"}, HDRFormats: []string{"hdr10", "hlg", "dv"},
		}
	}
	for _, tc := range []struct {
		name, env string
		compat    int
		transfer  string
		brand     string
		dv7       bool
	}{
		{"DV8.1", "CHAOS_DV81", 1, "smpte2084", "db1p", false},
		{"DV8.4", "CHAOS_DV84", 4, "arib-std-b67", "db4h", false},
		{"DV7-encode", "CHAOS_DV7", 1, "smpte2084", "db1p", true},
	} {
		input := os.Getenv(tc.env)
		if input == "" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			e := newRealEnv(t, WithoutHWDetection())
			ctx := context.Background()
			if !e.m.hardware().feat.hasEncoder("libx265") {
				t.Skip("libx265 is not available in this ffmpeg build")
			}
			dovi := e.m.hardware().doviTool
			if dovi == "" {
				t.Skip("dovi_tool is not available to the transcoder")
			}
			data, err := os.ReadFile(input)
			if err != nil {
				t.Fatal(err)
			}
			name := "source-" + tc.name + ".mkv"
			if !tc.dv7 {
				name = "source-" + tc.name + ".mp4"
			}
			e.writeTemp(t, name, data)
			info, err := e.m.Probe(ctx, e.url(name))
			if err != nil {
				t.Fatal(err)
			}
			v := info.Video()
			if v == nil || !v.DolbyVision {
				t.Fatalf("fixture is not Dolby Vision: %+v", v)
			}
			opts := allow()
			opts.Protocol = core.ProtocolDASH
			opts.DirectPlay, opts.DirectStream = false, false
			d := e.m.Decide(*info, vela(), opts)
			if d.Kind != core.DecisionTranscode || d.VideoCopy || d.VideoCodec != "hevc" || d.ToneMap || !d.ConvertDolbyVision || d.Container != ContainerFMP4 {
				t.Fatalf("DASH encode conversion decision = %+v", d)
			}
			if err := e.m.AdmitDecision(*info, d); err != nil {
				t.Fatalf("admission: %v", err)
			}
			id := "chaos-dash-dv-" + tc.name
			ds := startDASH(t, e.m, core.HLSRequest{SessionID: id, InputURL: e.url(name), Info: *info, Decision: d, SegmentDuration: 2 * time.Second})
			dvDASHVerify(t, e, info, dovi, ds, tc.compat, tc.transfer, tc.brand, v.DolbyVisionLevel)
			e.m.Stop(id)

			// A DASH resume/seek starts the encoder and sidecar at StartOffset;
			// segment 1's RPUs must still align with its encoded pictures.
			if info.Duration >= 4*time.Second {
				seekID := id + "-seek"
				seekDS := startDASH(t, e.m, core.HLSRequest{SessionID: seekID, InputURL: e.url(name), Info: *info, Decision: d,
					SegmentDuration: 2 * time.Second, StartOffset: 2 * time.Second})
				dvChaosVerify(t, e, info, dovi, dashGet(t, seekDS, 0, InitSegment), dashGet(t, seekDS, 0, 1), tc.compat, tc.transfer, "")
				e.m.Stop(seekID)
			}

			if !tc.dv7 {
				// DASH copy retention: a client that supports the source's DV8
				// variant gets the original init/RPUs with the matching MPD
				// signalling, without an encode.
				copyOpts := opts
				copyOpts.DirectStream = true
				cd := e.m.Decide(*info, vela(), copyOpts)
				if cd.Kind != core.DecisionRemux || !cd.VideoCopy || cd.ConvertDolbyVision || cd.StripDolbyVision || cd.Container != ContainerFMP4 {
					t.Fatalf("DASH DV8 copy decision = %+v", cd)
				}
				if err := e.m.AdmitDecision(*info, cd); err != nil {
					t.Fatalf("copy admission: %v", err)
				}
				cid := "chaos-dash-dv-copy-" + tc.name
				cds := startDASH(t, e.m, core.HLSRequest{SessionID: cid, InputURL: e.url(name), Info: *info, Decision: cd, SegmentDuration: 2 * time.Second})
				dvDASHVerify(t, e, info, dovi, cds, tc.compat, tc.transfer, tc.brand, v.DolbyVisionLevel)
				e.m.Stop(cid)
			}

			if tc.dv7 {
				// DASH copy conversion: a client that declares 8.1 but not 7
				// gets the copied HEVC base with converted RPUs, no encoder.
				copyOpts := opts
				copyOpts.DirectStream = true
				cd := e.m.Decide(*info, vela(), copyOpts)
				if cd.Kind != core.DecisionRemux || !cd.VideoCopy || !cd.ConvertDolbyVision || cd.StripDolbyVision || cd.Container != ContainerFMP4 {
					t.Fatalf("DASH copy conversion decision = %+v", cd)
				}
				if err := e.m.AdmitDecision(*info, cd); err != nil {
					t.Fatalf("copy admission: %v", err)
				}
				cid := "chaos-dash-dv-copy-" + tc.name
				cds := startDASH(t, e.m, core.HLSRequest{SessionID: cid, InputURL: e.url(name), Info: *info, Decision: cd, SegmentDuration: 2 * time.Second})
				init := dashGet(t, cds, 0, InitSegment)
				if !bytes.Contains(init, []byte("dvvC")) {
					t.Fatal("DASH copy init lacks dvvC")
				}
				rec := httptest.NewRecorder()
				cds.ServeManifest(rec, httptest.NewRequest(http.MethodGet, "/start.mpd", nil))
				if !strings.Contains(rec.Body.String(), `scte214:supplementalProfiles="db1p"`) {
					t.Fatalf("DASH copy MPD lacks db1p:\n%s", rec.Body.String())
				}
				dvChaosVerify(t, e, info, dovi, init, dashGet(t, cds, 0, 0), tc.compat, tc.transfer, "")
				e.m.Stop(cid)
			}
		})
	}
}

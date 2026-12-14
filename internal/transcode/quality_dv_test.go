package transcode

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func dv7QualityInfo(h int) core.MediaInfo {
	info := ladderInfo(h, 80000)
	v := &info.Streams[0]
	yes := true
	v.Codec, v.Profile, v.BitDepth = "hevc", "Main 10", 10
	v.ColorTransfer, v.ColorPrimaries, v.ColorSpace = "smpte2084", "bt2020", "bt2020nc"
	v.DolbyVision, v.DolbyVisionProfile, v.DolbyVisionCompatibilityID, v.DolbyVisionLevel = true, 7, 6, 6
	v.DolbyVisionConfigurationPresent, v.DolbyVisionBLPresent, v.DolbyVisionRPUPresent = &yes, &yes, &yes
	return info
}

func dv8QualityInfo(compat, h int) core.MediaInfo {
	info := dv7QualityInfo(h)
	v := &info.Streams[0]
	v.DolbyVisionProfile, v.DolbyVisionCompatibilityID = 8, compat
	if compat == 4 {
		v.ColorTransfer = "arib-std-b67"
	}
	return info
}

func velaDVCaps() core.ClientCaps {
	return core.ClientCaps{
		Product: "Vela", Platform: "iOS", HDR10: true, DolbyVision: true,
		DVProfiles: []int{5, 8}, DV81Declared: true, DV84Declared: true,
		HLSContainers: []string{"fmp4"}, Containers: []string{"mp4"},
		VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac", "ac3", "eac3"},
		HDRFormats: []string{"hdr10", "hlg", "dv"},
	}
}

func TestQualityExplicitDolbyVision81(t *testing.T) {
	info := dv7QualityInfo(2160)
	caps := velaDVCaps()
	support := QualitySupport{HEVC: true, ToneMap: true, DolbyVisionConversion: true}
	base := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, AudioStream: 1, SubtitleStream: -1, Container: ContainerFMP4, StripDolbyVision: true}

	variants, limits := VelaQualityVariants(info, base, caps, 0, 0, 0, support)
	if len(variants) == 0 {
		t.Fatalf("no variants: %+v", limits)
	}
	converted, sdr := 0, 0
	for _, v := range variants {
		r := v.Rung
		if r.DynamicRange == "sdr" {
			sdr++
			if v.Decision.ConvertDolbyVision {
				t.Fatalf("SDR variant carries encoding conversion: %+v", v)
			}
			continue
		}
		converted++
		if !v.Decision.ConvertDolbyVision || v.Decision.StripDolbyVision || v.Decision.VideoCopy {
			t.Fatalf("HDR variant not converted: %+v", v)
		}
		if r.DynamicRange != "dv" || r.SupplementalCodecs != "dvh1.08.06/db1p" {
			t.Fatalf("HDR variant signalling = %q/%q, want dv/dvh1.08.06/db1p", r.DynamicRange, r.SupplementalCodecs)
		}
		if r.Codec != "hevc" || r.ID[len(r.ID)-3:] != "-dv" {
			t.Fatalf("HDR variant identity = %+v", r)
		}
	}
	if converted == 0 || sdr == 0 {
		t.Fatalf("converted=%d sdr=%d variants=%+v", converted, sdr, variants)
	}

	// A 1080p variant of the 4K source scales the picture; the sidecar scales
	// the L5 active area with it, so the conversion still applies.
	found1080 := false
	capped, _ := VelaQualityVariants(info, base, caps, 1920, 1080, 0, support)
	for _, v := range capped {
		if v.Rung.Height == 1080 && v.Rung.DynamicRange == "dv" {
			found1080 = true
			if !v.Decision.ConvertDolbyVision || v.Decision.MaxHeight != 1080 {
				t.Fatalf("1080p converted variant = %+v", v)
			}
		}
	}
	if !found1080 {
		t.Fatalf("no converted 1080p variant: %+v", capped)
	}

	// Declared 8.1 is required; a client that only declares 8.4, 7, or no DV
	// gets the HDR10 base-layer variants.
	for _, tc := range []struct {
		name string
		mod  func(*core.ClientCaps)
	}{
		{"no DV81 declaration", func(c *core.ClientCaps) { c.DV81Declared = false }},
		{"DV profile variants exclude 8.1", func(c *core.ClientCaps) { c.DVProfileVariants = []string{"7", "8.4"} }},
		{"no Dolby Vision", func(c *core.ClientCaps) { c.DolbyVision = false }},
		{"no HDR10 display", func(c *core.ClientCaps) { c.HDR10 = false; c.HDRFormats = []string{"dv"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := velaDVCaps()
			tc.mod(&c)
			got, _ := VelaQualityVariants(info, base, c, 0, 0, 0, support)
			for _, v := range got {
				if v.Decision.ConvertDolbyVision || strings.HasSuffix(v.Rung.DynamicRange, "dv") || v.Rung.SupplementalCodecs != "" {
					t.Fatalf("unexpected conversion for %s: %+v", tc.name, v)
				}
			}
		})
	}

	// Without dovi_tool there is nothing to inject; keep the HDR10 encode.
	noTool, _ := VelaQualityVariants(info, base, caps, 0, 0, 0, QualitySupport{HEVC: true, ToneMap: true})
	for _, v := range noTool {
		if v.Decision.ConvertDolbyVision || v.Rung.DynamicRange == "dv" {
			t.Fatalf("conversion without dovi_tool: %+v", v)
		}
	}
}

func TestNativeHLSDolbyVision81ConversionSignaling(t *testing.T) {
	v := core.StreamInfo{Type: "video", Codec: "hevc", BitDepth: 10, Width: 3840, Height: 2160, DolbyVision: true,
		DolbyVisionProfile: 7, DolbyVisionLevel: 6, DolbyVisionCompatibilityID: 6, ColorTransfer: "smpte2084"}
	info := core.MediaInfo{Streams: []core.StreamInfo{v, {Type: "audio", Index: 1, Codec: "eac3"}}}
	// Copy remux: profile 7 becomes hvc1 + dvvC 8.1 in the init, advertised as
	// an HEVC base plus supplementary Dolby Vision 8.1.
	copyDec := core.Decision{VideoCopy: true, AudioCopy: true, Container: ContainerFMP4, AudioStream: 1, ConvertDolbyVision: true}
	attrs := HLSVariantAttributes(info, copyDec)
	if strings.Contains(attrs, "dvh1.07") || !strings.Contains(attrs, `CODECS="hvc1.`) {
		t.Fatalf("copy conversion CODECS = %s", attrs)
	}
	if !strings.Contains(attrs, ",VIDEO-RANGE=PQ") || !strings.Contains(attrs, `SUPPLEMENTAL-CODECS="dvh1.08.06/db1p"`) {
		t.Fatalf("copy conversion attributes = %s", attrs)
	}
	// Encoded transcode: same declarations with the encoded HEVC level.
	encDec := core.Decision{Kind: core.DecisionTranscode, VideoCodec: "hevc", AudioCopy: true, Container: ContainerFMP4, AudioStream: 1, MaxHeight: 1080, ConvertDolbyVision: true}
	attrs = HLSVariantAttributes(info, encDec)
	if !strings.Contains(attrs, `CODECS="hvc1.`) || !strings.Contains(attrs, ",VIDEO-RANGE=PQ") || !strings.Contains(attrs, `SUPPLEMENTAL-CODECS="dvh1.08.06/db1p"`) {
		t.Fatalf("encode conversion attributes = %s", attrs)
	}
	if geom := HLSVariantGeometry(info, encDec); !strings.Contains(geom, ",RESOLUTION=1920x1080") {
		t.Fatalf("encode conversion geometry = %s", geom)
	}
	// The same encode without a declared 8.1 conversion keeps plain HDR10.
	encDec.ConvertDolbyVision = false
	attrs = HLSVariantAttributes(info, encDec)
	if strings.Contains(attrs, "dvh1") || strings.Contains(attrs, "SUPPLEMENTAL-CODECS") || !strings.Contains(attrs, ",VIDEO-RANGE=PQ") {
		t.Fatalf("plain encode attributes = %s", attrs)
	}
}

func TestRungsLockedCarriesDolbyVision81(t *testing.T) {
	info := dv7QualityInfo(2160)
	caps := velaDVCaps()
	support := QualitySupport{HEVC: true, ToneMap: true, DolbyVisionConversion: true}
	base := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, AudioStream: 1, SubtitleStream: -1, Container: ContainerFMP4, StripDolbyVision: true}
	variants, _ := VelaQualityVariants(info, base, caps, 0, 0, 0, support)
	var chosen core.QualityVariant
	for _, q := range variants {
		if q.Rung.Height == 1080 && q.Decision.ConvertDolbyVision {
			chosen = q
			break
		}
	}
	if chosen.Rung.ID == "" {
		t.Fatal("no converted 1080p variant")
	}
	s := &Session{info: info, rungs: []rung{qualityRung(info, chosen)}}
	got := s.rungsLocked()
	if len(got) != 1 || got[0].DynamicRange != "dv" || got[0].SupplementalCodecs != "dvh1.08.06/db1p" ||
		!strings.HasPrefix(got[0].Codecs, "hvc1.") || got[0].Width != 1920 || got[0].Height != 1080 {
		t.Fatalf("converted rung metadata = %+v", got)
	}

	// A copied remux converted to 8.1 keeps its source geometry and advertises
	// the same supplementary codec. Its CODECS uses hvc1, not the source dvh1.
	copyDec := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, AudioStream: 1, SubtitleStream: -1, Container: ContainerFMP4, ConvertDolbyVision: true}
	baseRung := rung{id: "base", decision: copyDec, width: 3840, height: 2160, avgKbps: 80000, peakKbps: 80000, codecs: rungCodecs(info, copyDec, 2160)}
	s = &Session{info: info, rungs: []rung{baseRung}}
	got = s.rungsLocked()
	if len(got) != 1 || got[0].DynamicRange != "dv" || got[0].SupplementalCodecs != "dvh1.08.06/db1p" || !strings.HasPrefix(got[0].Codecs, "hvc1.") {
		t.Fatalf("copy-converted base rung metadata = %+v", got)
	}
}

func TestQualityExplicitDolbyVision81CPUOnly(t *testing.T) {
	info := dv7QualityInfo(2160)
	caps := velaDVCaps()
	base := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, AudioStream: 1, SubtitleStream: -1, Container: ContainerFMP4, ConvertDolbyVision: true}
	// CPU-only host: no hardware HEVC, libx265 plus dovi_tool available.
	support := QualitySupport{SoftwareHEVC: true, ToneMap: true, DolbyVisionConversion: true}
	variants, limits := VelaQualityVariants(info, base, caps, 0, 0, 0, support)
	if len(variants) == 0 {
		t.Fatalf("no CPU variants: %+v", limits)
	}
	converted, sdr := 0, 0
	for _, q := range variants {
		if q.Rung.DynamicRange == "sdr" {
			sdr++
			if q.Decision.ConvertDolbyVision || q.Decision.VideoCodec != "h264" || !q.Decision.ToneMap {
				t.Fatalf("CPU SDR variant = %+v", q)
			}
			continue
		}
		converted++
		if !q.Decision.ConvertDolbyVision || q.Decision.StripDolbyVision || q.Decision.VideoCodec != "hevc" || q.Decision.ToneMap || q.Rung.Codec != "hevc" {
			t.Fatalf("CPU converted variant = %+v", q)
		}
		if q.Rung.DynamicRange != "dv" || q.Rung.SupplementalCodecs != "dvh1.08.06/db1p" {
			t.Fatalf("CPU converted rung signalling = %+v", q.Rung)
		}
	}
	if converted == 0 || sdr == 0 {
		t.Fatalf("CPU converted=%d sdr=%d variants=%+v", converted, sdr, variants)
	}
	found1080 := false
	capped, _ := VelaQualityVariants(info, base, caps, 1920, 1080, 0, support)
	for _, q := range capped {
		if q.Rung.Height == 1080 && q.Decision.ConvertDolbyVision && q.Rung.DynamicRange == "dv" {
			found1080 = true
		}
	}
	if !found1080 {
		t.Fatalf("no CPU converted 1080p variant: %+v", capped)
	}

	// Without libx265, or without a convertible DV7 source, the menu keeps
	// its H.264 SDR behaviour.
	noSW := QualitySupport{ToneMap: true, DolbyVisionConversion: true}
	for _, q := range func() []core.QualityVariant { v, _ := VelaQualityVariants(info, base, caps, 0, 0, 0, noSW); return v }() {
		if q.Decision.ConvertDolbyVision || q.Rung.DynamicRange != "sdr" || q.Decision.VideoCodec != "h264" {
			t.Fatalf("no-libx265 variant changed: %+v", q)
		}
	}
	hdr := dv7QualityInfo(2160)
	hv := &hdr.Streams[0]
	hv.DolbyVision, hv.DolbyVisionProfile, hv.DolbyVisionCompatibilityID = false, 0, 0
	hv.DolbyVisionConfigurationPresent, hv.DolbyVisionBLPresent, hv.DolbyVisionRPUPresent = nil, nil, nil
	hdrBase := base
	hdrBase.ConvertDolbyVision, hdrBase.StripDolbyVision = false, true
	for _, q := range func() []core.QualityVariant {
		v, _ := VelaQualityVariants(hdr, hdrBase, caps, 0, 0, 0, support)
		return v
	}() {
		if q.Decision.ConvertDolbyVision || q.Rung.DynamicRange != "sdr" || q.Decision.VideoCodec != "h264" {
			t.Fatalf("non-DV HDR CPU variant changed: %+v", q)
		}
	}
}

func TestQualityExplicitDolbyVisionRetentionDV81AndDV84(t *testing.T) {
	for _, tc := range []struct {
		name   string
		info   core.MediaInfo
		brand  string
		codec  string
		expect string
	}{
		{"DV8.1", dv8QualityInfo(1, 2160), "db1p", "hevc", "dvh1.08.06/db1p"},
		{"DV8.4", dv8QualityInfo(4, 2160), "db4h", "hevc", "dvh1.08.06/db4h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps := velaDVCaps()
			// The base is a copied stream that kept its Dolby Vision; the
			// converted rungs attach retained RPUs to new encodes.
			base := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, AudioStream: 1, SubtitleStream: -1, Container: ContainerFMP4}
			for _, support := range []QualitySupport{
				{HEVC: true, ToneMap: true, DolbyVisionConversion: true},
				{SoftwareHEVC: true, ToneMap: true, DolbyVisionConversion: true},
			} {
				variants, limits := VelaQualityVariants(tc.info, base, caps, 0, 0, 0, support)
				converted, sdr := 0, 0
				for _, q := range variants {
					if q.Rung.DynamicRange == "sdr" {
						sdr++
						continue
					}
					converted++
					if !q.Decision.ConvertDolbyVision || q.Decision.VideoCodec != "hevc" || q.Decision.ToneMap || q.Rung.SupplementalCodecs != tc.expect || q.Rung.Codec != tc.codec {
						t.Fatalf("%s converted rung (%+v) = %+v", tc.name, support, q)
					}
				}
				if converted == 0 || sdr == 0 {
					t.Fatalf("%s converted=%d sdr=%d limits=%+v", tc.name, converted, sdr, limits)
				}
			}

			// Without the exact declaration the HDR rungs stay base-layer
			// only; on CPU they remain H.264 SDR.
			noDecl := caps
			if tc.info.Video().DolbyVisionCompatibilityID == 4 {
				noDecl.DV84Declared = false
			} else {
				noDecl.DV81Declared = false
			}
			variants, _ := VelaQualityVariants(tc.info, base, noDecl, 0, 0, 0, QualitySupport{SoftwareHEVC: true, ToneMap: true, DolbyVisionConversion: true})
			for _, q := range variants {
				if q.Decision.ConvertDolbyVision || q.Rung.DynamicRange == "dv" || q.Rung.SupplementalCodecs != "" {
					t.Fatalf("%s undocumented variant converted: %+v", tc.name, q)
				}
			}
			hwVariants, _ := VelaQualityVariants(tc.info, base, noDecl, 0, 0, 0, QualitySupport{HEVC: true, ToneMap: true, DolbyVisionConversion: true})
			for _, q := range hwVariants {
				if q.Decision.ConvertDolbyVision || q.Rung.DynamicRange == "dv" || q.Rung.SupplementalCodecs != "" {
					t.Fatalf("%s hardware undocumented variant converted: %+v", tc.name, q)
				}
			}
		})
	}
}

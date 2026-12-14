package transcode

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestDecideDolbyVision81Conversion(t *testing.T) {
	info := dv7QualityInfo(2160)
	caps := velaDVCaps()
	caps.Containers = []string{"mkv", "mp4"}
	pol := Policy{HEVCEncoder: true, HEVCHardware: true, DolbyVisionConversion: true}
	opts := allow()
	opts.Protocol = core.ProtocolHLS

	// Without dovi_tool the compatible base-layer original still direct plays.
	if d := Decide(info, caps, opts, Policy{HEVCEncoder: true}); d.Kind != core.DecisionDirectPlay || d.ConvertDolbyVision {
		t.Fatalf("no-tool direct plan = %+v", d)
	}
	// A declared 8.1 client and dovi_tool: the original steps aside for a
	// remux whose RPUs are converted to 8.1 instead of stripping Dolby Vision.
	d := Decide(info, caps, opts, pol)
	if d.Kind != core.DecisionRemux || !d.VideoCopy || !d.ConvertDolbyVision || d.StripDolbyVision || d.Container != ContainerFMP4 {
		t.Fatalf("copy conversion plan = %+v", d)
	}
	if d.VideoCodec != "hevc" {
		t.Fatalf("copy conversion codec = %q", d.VideoCodec)
	}

	// Forced transcode: HEVC HDR10 base retained and converted RPUs injected.
	forced := opts
	forced.DirectPlay, forced.DirectStream = false, false
	d = Decide(info, caps, forced, pol)
	if d.Kind != core.DecisionTranscode || d.VideoCopy || d.VideoCodec != "hevc" || d.ToneMap || !d.ConvertDolbyVision || d.Container != ContainerFMP4 {
		t.Fatalf("encode conversion plan = %+v", d)
	}

	// Retrying without conversion (profile delivery rejected 8.1) must keep
	// the HDR10 HEVC base, not turn into HDR10-unaware SDR or DV.
	noConvert := forced
	noConvert.DisableDolbyVisionConversion = true
	d = Decide(info, caps, noConvert, pol)
	if d.Kind != core.DecisionTranscode || d.VideoCodec != "hevc" || d.ToneMap || d.ConvertDolbyVision || d.StripDolbyVision {
		t.Fatalf("disabled conversion plan = %+v", d)
	}

	// DASH is fMP4 too: copy and forced transcode keep the same conversion
	// contract instead of degrading to the HDR10 base.
	dashCopy := opts
	dashCopy.Protocol = core.ProtocolDASH
	if d := Decide(info, caps, dashCopy, pol); d.Kind != core.DecisionRemux || !d.VideoCopy || !d.ConvertDolbyVision || d.StripDolbyVision || d.Container != ContainerFMP4 {
		t.Fatalf("DASH copy conversion plan = %+v", d)
	}
	dashForced := forced
	dashForced.Protocol = core.ProtocolDASH
	if d := Decide(info, caps, dashForced, pol); d.Kind != core.DecisionTranscode || d.VideoCopy || d.VideoCodec != "hevc" || d.ToneMap || !d.ConvertDolbyVision || d.Container != ContainerFMP4 {
		t.Fatalf("DASH encode conversion plan = %+v", d)
	}

	// No declared 8.1, explicit profile variants without 8.1, no DV,
	// download or no HDR10 display all fall back to the HDR10 base encode.
	for _, tc := range []struct {
		name string
		mod  func(*core.ClientCaps, *core.DecideOptions)
	}{
		{"no 8.1 declaration", func(c *core.ClientCaps, _ *core.DecideOptions) { c.DV81Declared = false }},
		{"variants exclude 8.1", func(c *core.ClientCaps, _ *core.DecideOptions) { c.DVProfileVariants = []string{"7", "8.4"} }},
		{"no Dolby Vision", func(c *core.ClientCaps, _ *core.DecideOptions) { c.DolbyVision = false }},
		{"no HDR10", func(c *core.ClientCaps, _ *core.DecideOptions) { c.HDR10 = false; c.HDRFormats = []string{"dv"} }},
		{"download", func(c *core.ClientCaps, _ *core.DecideOptions) { c.Download = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, o := caps, forced
			tc.mod(&c, &o)
			got := Decide(info, c, o, pol)
			if got.ConvertDolbyVision {
				t.Fatalf("%s still converted: %+v", tc.name, got)
			}
			if tc.name == "no HDR10" {
				if !got.ToneMap {
					t.Fatalf("no-HDR10 plan = %+v", got)
				}
			} else if got.VideoCopy || got.VideoCodec != "hevc" || got.ToneMap {
				t.Fatalf("%s lost the HDR10 HEVC base: %+v", tc.name, got)
			}
		})
	}
}

func TestDecideDolbyVision81ConversionCPUOnly(t *testing.T) {
	info := dv7QualityInfo(2160)
	caps := velaDVCaps()
	caps.Containers = []string{"mkv", "mp4"}
	cpu := Policy{HEVCSoftware: true, DolbyVisionConversion: true}
	opts := allow()
	opts.Protocol = core.ProtocolHLS
	forced := opts
	forced.DirectPlay, forced.DirectStream = false, false

	// Copy conversion rewrites RPUs in place and needs no HEVC encoder at all.
	d := Decide(info, caps, opts, Policy{DolbyVisionConversion: true})
	if d.Kind != core.DecisionRemux || !d.VideoCopy || !d.ConvertDolbyVision || d.Container != ContainerFMP4 {
		t.Fatalf("CPU copy conversion plan = %+v", d)
	}

	// CPU-only forced transcode: libx265 keeps the HDR10 base and the sidecar
	// injects converted 8.1 RPUs.
	d = Decide(info, caps, forced, cpu)
	if d.Kind != core.DecisionTranscode || d.VideoCopy || d.VideoCodec != "hevc" || d.ToneMap || !d.ConvertDolbyVision || d.Container != ContainerFMP4 {
		t.Fatalf("CPU encode conversion plan = %+v", d)
	}

	// Without libx265 the existing CPU policy (SDR H.264 tone-map) remains.
	d = Decide(info, caps, forced, Policy{DolbyVisionConversion: true})
	if d.Kind != core.DecisionTranscode || d.VideoCodec != "h264" || !d.ToneMap || d.ConvertDolbyVision {
		t.Fatalf("CPU conversion without libx265 = %+v", d)
	}

	// Overturning 8.1 (delivery retry) falls back to SDR H.264 on CPU: HDR is
	// only kept when the conversion is actually delivered.
	noConvert := forced
	noConvert.DisableDolbyVisionConversion = true
	d = Decide(info, caps, noConvert, cpu)
	if d.VideoCodec != "h264" || !d.ToneMap || d.ConvertDolbyVision {
		t.Fatalf("CPU disabled conversion plan = %+v", d)
	}

	// Software HEVC does not become a general HDR target on CPU-only hosts:
	// non-DV HDR10 sources and DV7 clients without an 8.1 declaration keep
	// the existing SDR H.264 tone-map.
	hdr := dv7QualityInfo(2160)
	hv := &hdr.Streams[0]
	hv.DolbyVision, hv.DolbyVisionProfile, hv.DolbyVisionCompatibilityID = false, 0, 0
	hv.DolbyVisionConfigurationPresent, hv.DolbyVisionBLPresent, hv.DolbyVisionRPUPresent = nil, nil, nil
	if d := Decide(hdr, caps, forced, cpu); d.VideoCodec != "h264" || !d.ToneMap || d.ConvertDolbyVision {
		t.Fatalf("non-DV HDR CPU plan changed: %+v", d)
	}
	no81 := caps
	no81.DV81Declared = false
	if d := Decide(info, no81, forced, cpu); d.VideoCodec != "h264" || !d.ToneMap || d.ConvertDolbyVision {
		t.Fatalf("DV7 without 8.1 CPU plan changed: %+v", d)
	}
}

func TestDecideDolbyVisionRetentionDV81AndDV84(t *testing.T) {
	for _, tc := range []struct {
		name       string
		info       core.MediaInfo
		compat     int
		brand      string
		videoRange string
	}{
		{"DV8.1", dv8QualityInfo(1, 1080), 1, "db1p", "PQ"},
		{"DV8.4", dv8QualityInfo(4, 1080), 4, "db4h", "HLG"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps := velaDVCaps()
			caps.Containers = []string{"mkv", "mp4"}
			opts := allow()
			opts.Protocol = core.ProtocolHLS
			opts.DirectPlay, opts.DirectStream = false, false

			// Copy/remux preserves the source profile without marking it as a
			// conversion; only the encode path attaches RPUs to new pictures.
			copyOpts := opts
			copyOpts.DirectStream = true
			if d := Decide(tc.info, caps, copyOpts, Policy{DolbyVisionConversion: true}); d.Kind != core.DecisionRemux || !d.VideoCopy || d.ConvertDolbyVision || d.StripDolbyVision {
				t.Fatalf("copy plan = %+v", d)
			}

			for _, pol := range []Policy{
				{HEVCEncoder: true, HEVCHardware: true, DolbyVisionConversion: true},
				{HEVCSoftware: true, DolbyVisionConversion: true},
			} {
				d := Decide(tc.info, caps, opts, pol)
				if d.Kind != core.DecisionTranscode || d.VideoCopy || d.VideoCodec != "hevc" || d.ToneMap || !d.ConvertDolbyVision || d.Container != ContainerFMP4 {
					t.Fatalf("encode plan (%+v) = %+v", pol, d)
				}
				attrs := HLSVariantAttributes(tc.info, d)
				if !strings.Contains(attrs, `SUPPLEMENTAL-CODECS="dvh1.08.06/`+tc.brand+`"`) || !strings.Contains(attrs, ",VIDEO-RANGE="+tc.videoRange) {
					t.Fatalf("encode attrs (%+v) = %s", pol, attrs)
				}
				out, ok := OutputDolbyVision(tc.info.Video())
				if !ok || out.DolbyVisionCompatibilityID != tc.compat || out.DolbyVisionProfile != 8 {
					t.Fatalf("output facts = %+v ok=%v", out, ok)
				}
				if tc.compat == 4 && out.ColorTransfer != "arib-std-b67" {
					t.Fatalf("8.4 output transfer = %q", out.ColorTransfer)
				}
			}

			// Omission of this exact variant declaration keeps the base layer
			// without Dolby Vision; it must not convert under the other one.
			noDecl := caps
			if tc.compat == 4 {
				noDecl.DV84Declared = false
			} else {
				noDecl.DV81Declared = false
			}
			hw := Policy{HEVCEncoder: true, HEVCHardware: true, DolbyVisionConversion: true}
			if d := Decide(tc.info, noDecl, opts, hw); d.ConvertDolbyVision {
				t.Fatalf("%s without declaration converted: %+v", tc.name, d)
			}
			cpu := Policy{HEVCSoftware: true, DolbyVisionConversion: true}
			if d := Decide(tc.info, noDecl, opts, cpu); d.ConvertDolbyVision || !d.ToneMap || d.VideoCodec != "h264" {
				t.Fatalf("%s CPU without declaration = %+v", tc.name, d)
			}
		})
	}
}

// Plex for Apple TV accepts a Dolby Vision decision and then never renders it;
// the registry quirk deliberately delivers the HDR10 base instead. Cover both
// HLS and DASH so enabling DASH conversion cannot bypass the quirk.
func TestDecidePlexAppleTVKeepsHDR10Base(t *testing.T) {
	info := dv7QualityInfo(2160)
	caps := core.ClientCaps{
		Product: "Plex for Apple TV", Platform: "tvOS", MaxHeight: 2160, HDR10: true, DolbyVision: true,
		DVProfiles: []int{7, 8}, DVProfileVariants: []string{"7", "8.1"}, DV81Declared: true,
		VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac", "ac3", "eac3"},
		Containers: []string{"mp4", "mkv", "mpegts"}, HLSContainers: []string{"fmp4"},
	}
	pol := Policy{HEVCEncoder: true, HEVCHardware: true, DolbyVisionConversion: true}
	for _, proto := range []string{core.ProtocolHLS, core.ProtocolDASH} {
		t.Run(proto, func(t *testing.T) {
			opts := allow()
			opts.Protocol = proto
			// A copy/remux must carry only the base layer.
			cd := Decide(info, caps, opts, pol)
			if cd.Kind != core.DecisionRemux || !cd.VideoCopy || cd.ConvertDolbyVision || !cd.StripDolbyVision {
				t.Fatalf("Apple TV copy plan = %+v", cd)
			}
			if !strings.Contains(cd.Reason, "native Plex Apple TV compatibility") {
				t.Fatalf("Apple TV copy reason = %q", cd.Reason)
			}
			// A forced encode keeps the HDR10 HEVC base, never converted DV.
			forced := opts
			forced.DirectPlay, forced.DirectStream = false, false
			ed := Decide(info, caps, forced, pol)
			if ed.Kind != core.DecisionTranscode || ed.VideoCodec != "hevc" || ed.ToneMap || ed.ConvertDolbyVision {
				t.Fatalf("Apple TV encode plan = %+v", ed)
			}
			if !strings.Contains(ed.Reason, "native Plex Apple TV compatibility") {
				t.Fatalf("Apple TV encode reason = %q", ed.Reason)
			}
		})
	}
}

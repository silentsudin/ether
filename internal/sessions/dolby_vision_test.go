package sessions

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func dv7SessionInfo() core.MediaInfo {
	yes := true
	return core.MediaInfo{
		Container: "mkv", BitrateKbps: 60000,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Profile: "Main 10", Width: 3840, Height: 2160, FrameRate: 23.976, BitDepth: 10,
				ColorTransfer: "smpte2084", ColorPrimaries: "bt2020", ColorSpace: "bt2020nc",
				CodecTag: "hvc1", DolbyVision: true, DolbyVisionProfile: 7, DolbyVisionCompatibilityID: 6, DolbyVisionLevel: 6,
				DolbyVisionConfigurationPresent: &yes, DolbyVisionBLPresent: &yes, DolbyVisionRPUPresent: &yes},
			{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000},
		},
	}
}

func TestStampEncodedDolbyVision81(t *testing.T) {
	info := dv7SessionInfo()
	s := *info.Video()
	d := core.Decision{Kind: core.DecisionTranscode, VideoCodec: "hevc", Container: transcode.ContainerFMP4, MaxHeight: 1080, ConvertDolbyVision: true}
	stampEncodedVideoRange(&s, d)
	if !s.DolbyVision || s.DolbyVisionProfile != 8 || s.DolbyVisionCompatibilityID != 1 ||
		s.DolbyVisionConfigurationPresent == nil || !*s.DolbyVisionConfigurationPresent ||
		s.DolbyVisionBLPresent == nil || !*s.DolbyVisionBLPresent ||
		s.DolbyVisionELPresent == nil || *s.DolbyVisionELPresent ||
		s.DolbyVisionRPUPresent == nil || !*s.DolbyVisionRPUPresent ||
		s.DolbyVisionLevel != 6 || s.ColorTransfer != "smpte2084" || s.CodecTag != "hvc1" ||
		s.Profile != "Main 10" || s.BitDepth != 10 || s.PixelFormat != "p010le" || s.DolbyVisionVersion != "1.0" {
		t.Fatalf("encoded DV8.1 facts = %+v", s)
	}
	if s.HDR10Plus == nil || *s.HDR10Plus {
		t.Fatal("encoded DV8.1 kept HDR10+")
	}

	// Copy conversion reports the same delivered signal without mutating the
	// source facts used to plan the remux.
	c := *info.Video()
	stampEncodedVideoRange(&c, core.Decision{VideoCopy: true, ConvertDolbyVision: true})
	if !c.DolbyVision || c.DolbyVisionProfile != 8 || c.DolbyVisionCompatibilityID != 1 ||
		c.DolbyVisionELPresent == nil || *c.DolbyVisionELPresent ||
		c.DolbyVisionBLPresent == nil || !*c.DolbyVisionBLPresent ||
		c.DolbyVisionRPUPresent == nil || !*c.DolbyVisionRPUPresent || c.CodecTag != "hvc1" {
		t.Fatalf("copy DV8.1 facts = %+v", c)
	}

	// The same encode without conversion still clears Dolby Vision and keeps
	// the HDR10 base facts.
	plain := *info.Video()
	stampEncodedVideoRange(&plain, core.Decision{Kind: core.DecisionTranscode, VideoCodec: "hevc", Container: transcode.ContainerFMP4, MaxHeight: 1080})
	if plain.DolbyVision || plain.DolbyVisionProfile != 0 || plain.ColorTransfer != "smpte2084" || plain.HDR10Plus == nil || *plain.HDR10Plus {
		t.Fatalf("plain HDR10 facts = %+v", plain)
	}
}

func TestProfileDeliveryAllowsEncodedDolbyVision81(t *testing.T) {
	info := dv7SessionInfo()
	profiles := &core.ClientCapabilityProfiles{
		DirectPlay: []core.ClientDirectPlayProfile{{MediaType: "video", Containers: []string{"mkv", "mp4"}, VideoCodecs: []string{"hevc", "h264"}, AudioCodecs: []string{"eac3", "aac"}}},
		Codecs: []core.ClientCodecProfile{{MediaType: "video", Codecs: []string{"hevc"},
			Conditions: []core.ClientProfileCondition{{Property: "VideoRangeType", Operator: "EqualsAny", Value: "DOVIWithHDR10|DOVIWithHDR10Plus|HDR10", Required: true}}}},
		Transcoding: []core.ClientTranscodeProfile{{MediaType: "video", Delivery: "hls", Containers: []string{"mp4"}, VideoCodecs: []string{"hevc"}, AudioCodecs: []string{"aac", "eac3"}}},
	}
	caps := core.ClientCaps{Protocol: "jellyfin", Profiles: profiles, Containers: []string{"mkv", "mp4"}, VideoCodecs: []string{"hevc", "h264"}, AudioCodecs: []string{"eac3", "aac"}, HDR10: true, DolbyVision: true, HLSContainers: []string{"fmp4"}}
	caps = applyProfileRangeCaps(caps)
	if !caps.DV81Declared {
		t.Fatalf("DOVIWithHDR10 profile did not declare 8.1: %+v", caps.DVProfiles)
	}
	dec := core.Decision{Kind: core.DecisionTranscode, VideoCopy: false, VideoCodec: "hevc", AudioCodec: "eac3", AudioCopy: true, AudioStream: 1, SubtitleStream: -1,
		Container: transcode.ContainerFMP4, MaxHeight: 1080, ConvertDolbyVision: true, BitrateKbps: 12000}
	if !profileDeliveryAllowed(profiles, dec, info, "hls") {
		t.Fatal("declared DOVIWithHDR10 profile rejected encoded DV8.1")
	}
	dec.MaxHeight = 2160
	if !profileDeliveryAllowed(profiles, dec, info, "hls") {
		t.Fatal("declared DOVIWithHDR10 profile rejected 4K encoded DV8.1")
	}
	// A DASH delivery is not declared by this profile and must be refused.
	if profileDeliveryAllowed(profiles, dec, info, "dash") {
		t.Fatal("undeclared DASH delivery accepted")
	}
}

func TestWriteRungVariantAdvertisesDolbyVision81(t *testing.T) {
	var b strings.Builder
	rung := core.HLSRung{
		ID: "1080p20000k-hevc-dv", Width: 1920, Height: 1080, Bandwidth: 22000000, AverageBandwidth: 20000000,
		Codecs: "hvc1.2.4.L150.90,mp4a.40.2", DynamicRange: "dv", SupplementalCodecs: "dvh1.08.06/db1p",
	}
	writeRungVariant(&b, rung, false)
	line := b.String()
	if !strings.Contains(line, `SUPPLEMENTAL-CODECS="dvh1.08.06/db1p"`) || !strings.Contains(line, ",VIDEO-RANGE=PQ") ||
		!strings.Contains(line, `CODECS="hvc1.2.4.L150.90,mp4a.40.2"`) {
		t.Fatalf("converted rung variant = %s", line)
	}
	// The same rung without conversion keeps plain HDR10 signalling.
	rung.DynamicRange, rung.SupplementalCodecs = "hdr10", ""
	b.Reset()
	writeRungVariant(&b, rung, false)
	if strings.Contains(b.String(), "SUPPLEMENTAL-CODECS") || strings.Contains(b.String(), "VIDEO-RANGE=PQ") {
		t.Fatalf("plain HDR10 rung advertised DV: %s", b.String())
	}
}

func dv84SessionInfo() core.MediaInfo {
	yes, no := true, false
	return core.MediaInfo{
		Container: "mp4", BitrateKbps: 12000,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Profile: "Main 10", Width: 1920, Height: 1080, FrameRate: 23.976, BitDepth: 10,
				ColorTransfer: "arib-std-b67", ColorPrimaries: "bt2020", ColorSpace: "bt2020nc",
				CodecTag: "hev1", DolbyVision: true, DolbyVisionProfile: 8, DolbyVisionCompatibilityID: 4, DolbyVisionLevel: 3,
				DolbyVisionConfigurationPresent: &yes, DolbyVisionBLPresent: &yes, DolbyVisionELPresent: &no, DolbyVisionRPUPresent: &yes},
			{Index: 1, Type: "audio", Codec: "aac", Channels: 2, SampleRate: 48000},
		},
	}
}

func TestStampEncodedDolbyVision84(t *testing.T) {
	info := dv84SessionInfo()
	s := *info.Video()
	d := core.Decision{Kind: core.DecisionTranscode, VideoCodec: "hevc", Container: transcode.ContainerFMP4, MaxHeight: 1080, ConvertDolbyVision: true}
	stampEncodedVideoRange(&s, d)
	if !s.DolbyVision || s.DolbyVisionProfile != 8 || s.DolbyVisionCompatibilityID != 4 ||
		s.ColorTransfer != "arib-std-b67" || s.CodecTag != "hvc1" ||
		s.DolbyVisionConfigurationPresent == nil || !*s.DolbyVisionConfigurationPresent ||
		s.DolbyVisionBLPresent == nil || !*s.DolbyVisionBLPresent ||
		s.DolbyVisionELPresent == nil || *s.DolbyVisionELPresent ||
		s.DolbyVisionRPUPresent == nil || !*s.DolbyVisionRPUPresent ||
		s.DolbyVisionLevel != 3 || s.DolbyVisionVersion != "1.0" {
		t.Fatalf("encoded DV8.4 facts = %+v", s)
	}
	if s.HDR10Plus == nil || *s.HDR10Plus {
		t.Fatal("encoded DV8.4 kept HDR10+")
	}
	// Without conversion the HLG base is kept but Dolby Vision is cleared.
	plain := *info.Video()
	stampEncodedVideoRange(&plain, core.Decision{Kind: core.DecisionTranscode, VideoCodec: "hevc", Container: transcode.ContainerFMP4, MaxHeight: 1080})
	if plain.DolbyVision || plain.DolbyVisionProfile != 0 || plain.ColorTransfer != "arib-std-b67" {
		t.Fatalf("plain HLG facts = %+v", plain)
	}
}

func TestProfileDeliveryAllowsEncodedDolbyVision84(t *testing.T) {
	info := dv84SessionInfo()
	profiles := &core.ClientCapabilityProfiles{
		DirectPlay: []core.ClientDirectPlayProfile{{MediaType: "video", Containers: []string{"mp4"}, VideoCodecs: []string{"hevc"}, AudioCodecs: []string{"aac"}}},
		Codecs: []core.ClientCodecProfile{{MediaType: "video", Codecs: []string{"hevc"},
			Conditions: []core.ClientProfileCondition{{Property: "VideoRangeType", Operator: "EqualsAny", Value: "DOVIWithHLG|HLG", Required: true}}}},
		Transcoding: []core.ClientTranscodeProfile{{MediaType: "video", Delivery: "hls", Containers: []string{"mp4"}, VideoCodecs: []string{"hevc"}, AudioCodecs: []string{"aac"}}},
	}
	caps := core.ClientCaps{Protocol: "jellyfin", Profiles: profiles, Containers: []string{"mp4"}, VideoCodecs: []string{"hevc"}, AudioCodecs: []string{"aac"}, HDR10: true, DolbyVision: true, HLSContainers: []string{"fmp4"}}
	caps = applyProfileRangeCaps(caps)
	if !caps.DV84Declared {
		t.Fatalf("DOVIWithHLG profile did not declare 8.4: %+v", caps.DVProfiles)
	}
	if caps.DV81Declared {
		t.Fatal("DOVIWithHLG profile declared 8.1")
	}
	dec := core.Decision{Kind: core.DecisionTranscode, VideoCodec: "hevc", AudioCodec: "aac", AudioCopy: true, AudioStream: 1, SubtitleStream: -1,
		Container: transcode.ContainerFMP4, MaxHeight: 1080, ConvertDolbyVision: true, BitrateKbps: 12000}
	if !profileDeliveryAllowed(profiles, dec, info, "hls") {
		t.Fatal("declared DOVIWithHLG profile rejected encoded DV8.4")
	}
}

func TestWriteRungVariantAdvertisesDolbyVision84(t *testing.T) {
	var b strings.Builder
	rung := core.HLSRung{
		ID: "1080p12000k-hevc-dv", Width: 1920, Height: 1080, Bandwidth: 14000000, AverageBandwidth: 12000000,
		Codecs: "hvc1.2.4.L120.90,mp4a.40.2", DynamicRange: "dv", SupplementalCodecs: "dvh1.08.03/db4h",
	}
	writeRungVariant(&b, rung, false)
	line := b.String()
	if !strings.Contains(line, `SUPPLEMENTAL-CODECS="dvh1.08.03/db4h"`) || !strings.Contains(line, ",VIDEO-RANGE=HLG") {
		t.Fatalf("converted DV8.4 rung variant = %s", line)
	}
}

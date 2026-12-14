package transcode

import (
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// QualitySupport is a snapshot of the local encoder and filter inventory.
// Planning must never probe hardware or start a process.
type QualitySupport struct {
	HEVC                  bool // hardware HEVC encoder selected for the explicit menu
	SoftwareHEVC          bool // libx265 is available for a DV7->8.1 HDR encode
	ToneMap               bool
	DolbyVision5          bool
	DolbyVisionConversion bool
}

func (m *Manager) QualitySupport() QualitySupport {
	return qualitySupportFor(m.hardware())
}

func qualitySupportFor(st *hardwareState) QualitySupport {
	if st == nil {
		return QualitySupport{}
	}
	_, hw := videoEncoder("hevc", st.hw, st.feat)
	return QualitySupport{
		HEVC: hw, SoftwareHEVC: st.feat.hasEncoder("libx265"),
		ToneMap:      len(toneMapPaths(st.feat, st.hw)) > 0 || st.feat.vaapiToneMap != nil,
		DolbyVision5: st.feat.hasFilter("tonemapx"), DolbyVisionConversion: st.doviTool != "",
	}
}

// VelaQualityVariants is an explicit menu, independent of the throughput-drop
// heuristics in buildRungs. Same-resolution bitrate choices are intentional.
// All bitrates here are video targets; audio is added exactly once.
func VelaQualityVariants(info core.MediaInfo, base core.Decision, caps core.ClientCaps, maxWidth, maxHeight, maxKbps int, support QualitySupport) ([]core.QualityVariant, []core.QualityLimitation) {
	return qualityVariants(info, base, caps, maxWidth, maxHeight, maxKbps, support, false)
}

// AdaptiveQualitySupport includes software HEVC for the lower-resolution ladder.
func (m *Manager) AdaptiveQualitySupport(info core.MediaInfo, base core.Decision) QualitySupport {
	st := m.hardware()
	support := qualitySupportFor(st)
	base.VideoCodec = "hevc"
	encoder, _ := (runSpec{Info: info, Decision: base, Accel: st.hw, Features: st.feat}).videoEncoder()
	support.HEVC = encoder != "libx264"
	return support
}

// AdaptiveQualityVariants stays within the decoder family and range of the
// negotiated HLS output. The explicit quality menu can offer other formats.
func AdaptiveQualityVariants(info core.MediaInfo, base core.Decision, caps core.ClientCaps, maxWidth, maxHeight, maxKbps int, support QualitySupport) ([]core.QualityVariant, []core.QualityLimitation) {
	return qualityVariants(info, base, caps, maxWidth, maxHeight, maxKbps, support, true)
}

// AdaptiveAudio gives each muxed variant the same AAC-LC output, including
// an encoded sample clock on the video-copy rung.
func AdaptiveAudio(info core.MediaInfo, base core.Decision, caps core.ClientCaps) (core.Decision, bool) {
	a := pickAudio(info, base.AudioStream)
	if a == nil {
		return base, true
	}
	if !caps.SupportsAudio("aac") {
		return base, false
	}
	base.AudioStream = a.Index
	base.AudioCodec, base.AudioCopy = "aac", false
	base.AudioChannels, base.AudioSampleRate, base.AudioBitrateKbps = targetAudioChannels("aac", a), 48000, 0
	applyAudioLimits(&base, a, caps)
	if base.AudioSampleRate != 48000 {
		return base, false
	}
	base.Kind = core.DecisionTranscode
	return base, true
}

func qualityVariants(info core.MediaInfo, base core.Decision, caps core.ClientCaps, maxWidth, maxHeight, maxKbps int, support QualitySupport, adaptive bool) ([]core.QualityVariant, []core.QualityLimitation) {
	v := info.Video()
	if v == nil || v.Width <= 0 || v.Height <= 0 {
		return nil, nil
	}
	var out []core.QualityVariant
	var limits []core.QualityLimitation
	codec := "h264"
	sourceRange := encodedRange(v)
	if support.HEVC && caps.SupportsVideo("hevc") &&
		(!caps.SupportsVideo("h264") || sourceRange != rangeSDR && sourceRange != rangeDV &&
			slices.Contains(caps.HDRFormats, sourceRange) && !caps.ExplicitNoHDR) {
		codec = "hevc"
	}
	// Encoded Dolby Vision 8.1 is possible only where the HDR10 base is kept in
	// HEVC fMP4. The explicit Vela quality menu drives forced transcodes, so
	// the conversion has to be attached to each eligible rung, not only the
	// session's base decision.
	convertBase := support.DolbyVisionConversion && canConvertDV81Encoded(v, caps, core.DecideOptions{Protocol: core.ProtocolHLS, DirectPlay: false, DirectStream: true}) &&
		(base.Container == "" || base.Container == ContainerFMP4)
	// A CPU-only host normally offers H.264 SDR rungs. When the base decision
	// is a DV7 conversion, libx265 can encode the HDR10 base for the converted
	// rungs; only those rungs keep HEVC/HDR, the SDR fallback stays H.264.
	if !adaptive && convertBase && support.SoftwareHEVC && codec != "hevc" && caps.SupportsVideo("hevc") &&
		sourceRange != rangeSDR && sourceRange != rangeDV &&
		slices.Contains(caps.HDRFormats, sourceRange) && !caps.ExplicitNoHDR {
		codec = "hevc"
	}
	dr := rangeSDR
	if adaptive {
		_, _, codec, dr = qualityMetadata(info, rung{decision: base})
		if codec != "h264" && codec != "hevc" {
			return nil, nil
		}
		if codec == "hevc" && !support.HEVC && !support.SoftwareHEVC {
			return nil, []core.QualityLimitation{{Height: v.Height, Reason: "encoder_hevc_unavailable"}}
		}
		if dr == rangeDV || (codec != "hevc" && dr != rangeSDR) {
			return nil, []core.QualityLimitation{{Height: v.Height, Reason: "dynamic_range_unavailable"}}
		}
	}
	keepHDR := codec == "hevc" && sourceRange != rangeSDR && sourceRange != rangeDV && slices.Contains(caps.HDRFormats, sourceRange) && !caps.ExplicitNoHDR
	type qualityStep struct{ height, video int }
	sourceSize := false
	steps := []qualityStep{{2160, 40000}, {1080, 20000}, {1080, 12000}, {1080, 8000}, {720, 6000}, {720, 4000}, {480, 1500}, {360, 800}}
	if adaptive && codec == "hevc" && base.ToneMap {
		for n := range steps {
			if steps[n].height >= 720 {
				steps[n].video = min(steps[n].video*6/10, bitrateCeiling(steps[n].height, codec))
			}
		}
	}
	var cappedVideo int
	if adaptive && maxKbps > 0 {
		average := min(maxKbps*10/12, maxKbps-100)
		cappedVideo = average - decisionAudioKbps(info, base)
	}
	// The copy clock may be unavailable even on a fast link. Offer a
	// source-size encode under the peak budget before the standard steps.
	if adaptive && base.VideoCopy {
		w, sourceHeight := displaySize(v)
		h := minPositive(sourceHeight, maxHeight, caps.VideoMaxHeights[codec])
		if maxWidth > 0 && maxWidth < w {
			h = min(h, even(sourceHeight*maxWidth/w))
		}
		target := bitrateCeiling(h, codec)
		if maxKbps > 0 {
			target = min(target, cappedVideo)
		}
		if h > 480 && target >= bitrateCeiling(h, codec)/4 {
			steps = append([]qualityStep{{h, target}}, steps...)
			sourceSize = true
		}
	}
	for index, step := range steps {
		if adaptive && maxKbps > 0 && step.height == 360 && cappedVideo >= minRungVideoKbps {
			step.video = min(step.video, cappedVideo)
		}
		if adaptive && step.height > 720 && step.video > bitrateCeiling(step.height, codec) {
			continue
		}
		// Use source naming classes (width for scope movies), never duplicate a
		// taller class by clamping it to the source dimensions.
		if v.Height < step.height && v.Width < step.height*16/9 {
			continue
		}
		w, h := fitRungBox(v, step.height)
		if sourceSize && index == 0 {
			w, h = displayOutputSize(v, step.height)
		}
		ranges := []string{rangeSDR}
		if adaptive {
			ranges = []string{dr}
		} else if keepHDR {
			ranges = []string{sourceRange}
			if step.height == 2160 {
				ranges = append(ranges, rangeSDR)
			}
		}
		for _, dr := range ranges {
			stepCodec := codec
			videoKbps := step.video
			if !adaptive && dr == rangeSDR {
				hevcToneMap := base.ToneMap && base.VideoCodec == "hevc" && support.HEVC &&
					caps.SupportsVideo("hevc") && qualityHEVCProfileAllowed(caps.VideoProfiles["hevc"], dr) &&
					caps.VideoLevels["hevc"] == 0 && (caps.VideoMaxHeights["hevc"] == 0 || h <= caps.VideoMaxHeights["hevc"])
				if hevcToneMap {
					stepCodec, videoKbps = "hevc", step.video*6/10
				} else if caps.SupportsVideo("h264") {
					stepCodec = "h264"
				}
			}
			reason := ""
			switch {
			case !slices.Contains(caps.VideoCodecs, stepCodec):
				reason = "decoder_unavailable"
			case (maxWidth > 0 && w > maxWidth) || (maxHeight > 0 && h > maxHeight):
				reason = "resolution_limit"
			case caps.VideoMaxHeights[stepCodec] > 0 && h > caps.VideoMaxHeights[stepCodec]:
				reason = "decoder_resolution_limit"
			case stepCodec == "hevc" && !qualityHEVCProfileAllowed(caps.VideoProfiles[stepCodec], dr):
				reason = "decoder_profile_limit"
			case v.DolbyVision && v.DolbyVisionProfile == 5 && !support.DolbyVision5:
				reason = "encoder_dv5_tonemap_unavailable"
			case sourceRange != rangeSDR && dr == rangeSDR && !support.ToneMap:
				reason = "encoder_tonemap_unavailable"
			}
			d := base
			d.Kind, d.VideoCopy, d.VideoCodec = core.DecisionTranscode, false, stepCodec
			d.Enhancement = core.VideoEnhancement{}
			d.MaxHeight = h
			d.H264Level, d.H264FrameRate = 0, 0
			d.ToneMap = sourceRange != rangeSDR && dr == rangeSDR
			convertVariant := convertBase && stepCodec == "hevc" && !d.ToneMap && dr != rangeSDR &&
				(!adaptive || base.ConvertDolbyVision || !base.VideoCopy)
			d.ConvertDolbyVision = convertVariant
			d.StripDolbyVision = v.DolbyVision && !convertVariant
			audio := decisionAudioKbps(info, d)
			d.BitrateKbps = videoKbps + audio
			peak := peakKbps(d.BitrateKbps)
			if limit := caps.VideoLevels[stepCodec]; reason == "" && stepCodec == "hevc" && limit > 0 {
				// Only the adaptive encoder enforces an advertised HEVC level.
				level := adaptiveHEVCLevel(rung{width: w, height: h, peakKbps: peak}, v.FrameRate)
				if !adaptive || v.FrameRate <= 0 || level == 0 || level > limit {
					reason = "decoder_level_unverified"
				}
			}
			if maxKbps > 0 && peak > maxKbps {
				reason = "bitrate_limit"
			}
			if reason != "" {
				limits = append(limits, core.QualityLimitation{Height: step.height, Reason: reason})
				continue
			}
			rungDR := dr
			supplemental := ""
			if convertVariant {
				rungDR = rangeDV
				brand := "db1p"
				if t, ok := dvTargetFor(v); ok {
					brand = t.brand()
				}
				supplemental = dv8Supplemental(v.DolbyVisionLevel, brand)
			}
			id := fmt.Sprintf("%dp%dk-%s-%s", step.height, videoKbps, stepCodec, rungDR)
			if slices.ContainsFunc(out, func(q core.QualityVariant) bool { return q.Rung.ID == id }) {
				continue
			}
			d.Reason = "explicit Vela quality " + id
			d.ReasonCode = ""
			out = append(out, core.QualityVariant{StepHeight: step.height, Decision: d, Rung: core.HLSRung{ID: id, Width: w, Height: h, VideoBitrate: videoKbps * 1000, PeakVideoBitrate: qualityPeakVideoKbps(peak, audio) * 1000, Codec: stepCodec, DynamicRange: rungDR, SupplementalCodecs: supplemental, AverageBandwidth: d.BitrateKbps * 1000, Bandwidth: peak * 1000}})
		}
	}
	if !adaptive && sourceRange != rangeSDR && !keepHDR {
		reason := "display_hdr_undeclared"
		if !support.HEVC {
			reason = "encoder_hevc_hdr_unavailable"
		} else if !slices.Contains(caps.VideoCodecs, "hevc") {
			reason = "decoder_hevc_unavailable"
		}
		limits = append(limits, core.QualityLimitation{Height: v.Height, Reason: reason})
	}
	return out, limits
}

// Apply the session muxer's audio rules before comparing a quality variant
// with the base. Some manual variants still carry a copied audio decision.
func adaptiveQualityVariant(info core.MediaInfo, container string, q core.QualityVariant) core.QualityVariant {
	d := q.Decision
	d.Container = container
	if d.AudioStream < 0 {
		if a := pickAudio(info, -1); a != nil {
			d.AudioStream = a.Index
		}
	}
	d = segmentableAudio(info, d)
	if d.AudioCopy && d.AudioCodec == "" {
		if a := findStream(info, d.AudioStream, "audio"); a != nil {
			d.AudioCodec = a.Codec
		}
	}
	if q.Rung.VideoBitrate > 0 {
		d.BitrateKbps = q.Rung.VideoBitrate/1000 + decisionAudioKbps(info, d)
		q.Rung.AverageBandwidth = d.BitrateKbps * 1000
		q.Rung.Bandwidth = peakKbps(d.BitrateKbps) * 1000
	}
	q.Decision = d
	return q
}

func qualityRung(info core.MediaInfo, q core.QualityVariant) rung {
	return rung{id: q.Rung.ID, decision: q.Decision, width: q.Rung.Width, height: q.Rung.Height, avgKbps: q.Rung.AverageBandwidth / 1000, peakKbps: q.Rung.Bandwidth / 1000, codecs: rungCodecs(info, q.Decision, q.Rung.Height)}
}

func qualityMetadata(info core.MediaInfo, r rung) (video, peak int, codec, dr string) {
	codec, dr = r.decision.VideoCodec, rangeSDR
	if v := info.Video(); v != nil {
		if r.decision.VideoCopy {
			codec = v.Codec
			dr = dynamicRange(v)
			if r.decision.StripDolbyVision {
				dr = encodedRange(v)
			}
		} else if codec == "hevc" && !r.decision.ToneMap {
			dr = encodedRange(v)
		}
		if r.decision.ConvertDolbyVision {
			dr = rangeDV
		}
	}
	video = videoBitrate(info, r.decision) * 1000
	if r.decision.VideoCopy {
		video = max(0, r.avgKbps-decisionAudioKbps(info, r.decision)) * 1000
	}
	// Match the payload budget boundHLSRate reserves for maxrate plus the
	// VBV reservoir over the HLS peak window, excluding audio/mux overhead.
	peak = max(video, qualityPeakVideoKbps(r.peakKbps, decisionAudioKbps(info, r.decision))*1000)
	if r.decision.VideoCopy {
		peak = max(video, (r.peakKbps-decisionAudioKbps(info, r.decision))*1000)
	}
	return
}

// HDROutput reports a decision whose HLS output carries HDR (PQ or HLG,
// including a Dolby Vision copy) rather than SDR.
func HDROutput(info core.MediaInfo, d core.Decision) bool {
	if info.Video() == nil {
		return false
	}
	_, _, _, dr := qualityMetadata(info, rung{decision: d})
	return dr != rangeSDR
}

func qualityHEVCProfileAllowed(profiles []string, dr string) bool {
	if len(profiles) == 0 {
		return true
	}
	want := "main"
	if dr != rangeSDR {
		want = "main10"
	}
	for _, profile := range profiles {
		if strings.ReplaceAll(strings.ToLower(profile), " ", "") == want {
			return true
		}
	}
	return false
}

func qualityPeakVideoKbps(totalPeak, audio int) int {
	return max(0, ((totalPeak-16)*10+10)/11-audio)
}

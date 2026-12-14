package transcode

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const maxDVSegment = 256 << 20

var rpuStart = []byte{0, 0, 0, 1}

// dv81Init describes the same HEVC base layer with a single-layer Dolby Vision
// configuration. FFmpeg writes the original profile 7 record as stream side
// data. The sample description stays hvc1 for HDR10 compatibility.
type dv81Init struct {
	track     uint32
	nalLength int
	timescale uint32
	editShift int64 // the track's edit-list media_time; presentation = composition - editShift
}

// dvInitFromInit reads the video track facts an encoded fMP4 init carries:
// track id, NAL length size, timescale and edit-list shift.
func dvInitFromInit(init []byte) (dv81Init, error) {
	entries, err := initSampleEntries(init)
	if err != nil {
		return dv81Init{}, err
	}
	for _, entry := range entries {
		if entry.box.typ != "hvc1" && entry.box.typ != "hev1" {
			continue
		}
		hvcc, ok := entry.child(init, "hvcC")
		if !ok || len(hvcc.payload(init)) < 23 {
			return dv81Init{}, errors.New("Dolby Vision conversion needs an HEVC configuration")
		}
		cfg := dv81Init{nalLength: int(hvcc.payload(init)[21]&3) + 1}
		if len(entry.path) >= 2 {
			if track, err := parseTrak(init, entry.path[0], entry.path[1]); err == nil {
				cfg.track, cfg.timescale, cfg.editShift = track.TrackID, track.Timescale, track.EditShift
				if track.EditBad || track.TrackID == 0 || track.Timescale == 0 {
					return dv81Init{}, errors.New("Dolby Vision conversion needs a mappable video track")
				}
				return cfg, nil
			}
		}
		return dv81Init{}, errors.New("Dolby Vision conversion needs a mappable video track")
	}
	return dv81Init{}, errors.New("Dolby Vision conversion needs an HEVC video track")
}

// patchDV81Init rewrites the video sample entry's Dolby Vision configuration
// as single-layer profile 8.1 (base layer compatibility 1) and returns what
// the segment rewriter needs: the video track id and NAL length field size.
func patchDV81Init(init []byte, level int) (dv81Init, []byte, error) {
	return patchDolbyVisionInit(init, level, 1)
}

// patchDolbyVisionInit rewrites the video sample entry's Dolby Vision
// configuration to single-layer profile 8 with compatibility ID 1 (HDR10 base,
// 8.1) or 4 (HLG base, 8.4). It also adds the dby1 fMP4 brand and removes the
// profile 7/8.4 configuration boxes and enhancement-layer (hvcE) box.
func patchDolbyVisionInit(init []byte, level int, compat int) (dv81Init, []byte, error) {
	if compat != 1 && compat != 4 {
		return dv81Init{}, nil, errors.New("Dolby Vision conversion needs compatibility ID 1 or 4")
	}
	// Dolby Vision fMP4 carries the dby1 compatible brand (Eventide's working
	// client proxy adds it; ffprobe's DV fMP4 fixtures carry it too).
	init = withDby1Brand(init)
	entries, err := initSampleEntries(init)
	if err != nil {
		return dv81Init{}, nil, err
	}
	for _, entry := range entries {
		if entry.box.typ != "hvc1" {
			continue
		}
		if entry.kids < 0 || entry.kids > entry.box.end {
			return dv81Init{}, nil, errors.New("Dolby Vision conversion needs an HEVC sample entry")
		}
		hvcc, ok := entry.child(init, "hvcC")
		if !ok || len(hvcc.payload(init)) < 23 {
			return dv81Init{}, nil, errors.New("Dolby Vision conversion needs an HEVC configuration")
		}
		track, err := parseTrak(init, entry.path[0], entry.path[1])
		if err != nil || track.TrackID == 0 || level < 1 || level > 63 || track.Timescale == 0 || track.EditBad {
			return dv81Init{}, nil, errors.New("Dolby Vision conversion needs a video track and level")
		}
		config := dv81Init{track: track.TrackID, nalLength: int(hvcc.payload(init)[21]&3) + 1}
		config.timescale, config.editShift = track.Timescale, track.EditShift
		box := makeMP4Box("dvvC", make([]byte, 24))
		p := box[8:]
		// DOVIDecoderConfigurationRecord: dv_version_major=1, minor=0;
		// profile 8, level; rpu present, no enhancement layer, base present;
		// base-layer signal compatibility id 1 (HDR10) or 4 (HLG).
		p[0], p[2], p[3], p[4] = 1, 8<<1|byte(level>>5), byte(level<<3)|5, byte(compat)<<4
		// Rebuild the sample entry with only the base-layer children plus the
		// 8.1 dvvC: drop profile 7/8.4 configuration boxes and the enhancement
		// layer configuration (hvcE) whose EL NALs the segment rewriter drops.
		kids, err := readBoxes(init, entry.kids, entry.box.end)
		if err != nil {
			return dv81Init{}, nil, err
		}
		rebuilt := make([]byte, 0, entry.box.end-entry.box.start+len(box))
		rebuilt = append(rebuilt, init[entry.box.start:entry.kids]...)
		for _, kid := range kids {
			switch kid.typ {
			case "dvcC", "dvvC", "dvwC", "hvcE":
				continue
			}
			rebuilt = append(rebuilt, init[kid.start:kid.end]...)
		}
		rebuilt = append(rebuilt, box...)
		binary.BigEndian.PutUint32(rebuilt[:4], uint32(len(rebuilt)))
		updated, err := replaceBox(init, entry.path, entry.box, rebuilt)
		if err != nil {
			return dv81Init{}, nil, err
		}
		return config, updated, nil
	}
	return dv81Init{}, nil, errors.New("Dolby Vision conversion needs an hvc1 video track")
}

// withDby1Brand appends the Dolby Vision fMP4 compatible brand to ftyp. An
// init without a well-formed ftyp or that already carries dby1 is unchanged.
func withDby1Brand(init []byte) []byte {
	top, err := readBoxes(init, 0, len(init))
	if err != nil && len(top) == 0 {
		return init
	}
	for _, box := range top {
		if box.typ != "ftyp" {
			continue
		}
		p := box.payload(init)
		if len(p) < 8 || len(p)%4 != 0 {
			return init
		}
		for at := 8; at+4 <= len(p); at += 4 {
			if string(p[at:at+4]) == "dby1" {
				return init
			}
		}
		next := make([]byte, 0, len(p)+4)
		next = append(next, p...)
		next = append(next, "dby1"...)
		updated, err := replaceBox(init, nil, box, makeMP4Box("ftyp", next))
		if err != nil {
			return init
		}
		return updated
	}
	return init
}

func makeMP4Box(typ string, payload []byte) []byte {
	box := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(box, uint32(len(box)))
	copy(box[4:], typ)
	copy(box[8:], payload)
	return box
}

// convertRPUs sends just the metadata to dovi_tool in decode order. Its editor
// processes the list in place, so it needs neither timestamps nor a picture.
func convertRPUs(ctx context.Context, runner Runner, tool, dir string, input []byte, count int) ([][]byte, error) {
	work, err := os.MkdirTemp(dir, ".rpu-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	in, out, mode := filepath.Join(work, "input.bin"), filepath.Join(work, "output.bin"), filepath.Join(work, "mode.json")
	if err := os.WriteFile(in, input, 0600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(mode, []byte(`{"mode":2}`), 0600); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	stderr := &tailWriter{}
	if err := runner.Run(ctx, Command{Path: tool, Args: []string{"editor", "-i", in, "-j", mode, "-o", out}, Stderr: stderr}); err != nil {
		return nil, fmt.Errorf("convert Dolby Vision metadata: %w (%s)", err, stderr.String())
	}
	data, err := os.ReadFile(out)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(data, rpuStart) {
		return nil, errors.New("invalid Dolby Vision metadata output")
	}
	units := bytes.Split(data[len(rpuStart):], rpuStart)
	if len(units) != count {
		return nil, fmt.Errorf("Dolby Vision converter returned %d of %d metadata units", len(units), count)
	}
	for i, unit := range units {
		if len(unit) < 3 || unit[0] != 0x19 {
			return nil, errors.New("Dolby Vision converter returned an invalid RPU")
		}
		// The editor uses raw RPU units without the HEVC NAL header.
		units[i] = append([]byte{0x7c, 0x01}, unit...)
	}
	return units, nil
}

// dvTarget is the single-layer profile 8 variant an encoded stream can carry
// for a Dolby Vision source: compatibility ID 1 (HDR10 base, 8.1) or 4 (HLG
// base, 8.4).
type dvTarget struct {
	Compat int
	Base   string
}

func (t dvTarget) brand() string {
	if t.Compat == 4 {
		return "db4h"
	}
	return "db1p"
}

// dvTargetFor reports whether v is a Dolby Vision HEVC source whose base layer
// and RPUs can be retained through an encode as a profile 8 variant:
//   - profile 7 (Blu-ray, HDR10 base, compatibility 6) -> profile 8.1
//   - profile 8.1 (HDR10 base, compatibility 1) -> profile 8.1
//   - profile 8.4 (HLG base, compatibility 4) -> profile 8.4
func dvTargetFor(v *core.StreamInfo) (dvTarget, bool) {
	if v == nil || !v.DolbyVision || v.Codec != "hevc" || v.DolbyVisionLevel < 1 || v.DolbyVisionLevel > 63 ||
		(v.DolbyVisionBLPresent != nil && !*v.DolbyVisionBLPresent) ||
		(v.DolbyVisionRPUPresent != nil && !*v.DolbyVisionRPUPresent) {
		return dvTarget{}, false
	}
	base := rangeOfDVBase(v)
	switch v.DolbyVisionProfile {
	case 7:
		if v.DolbyVisionCompatibilityID == 6 && base == rangeHDR10 {
			return dvTarget{Compat: 1, Base: rangeHDR10}, true
		}
	case 8:
		switch v.DolbyVisionCompatibilityID {
		case 1:
			if base == rangeHDR10 {
				return dvTarget{Compat: 1, Base: rangeHDR10}, true
			}
		case 4:
			if base == rangeHLG {
				return dvTarget{Compat: 4, Base: rangeHLG}, true
			}
		}
	}
	return dvTarget{}, false
}

// outputDolbyVision describes the delivered picture for a target variant.
func outputDolbyVision(v *core.StreamInfo, t dvTarget) core.StreamInfo {
	out := *v
	yes, no := true, false
	out.DolbyVision = true
	out.DolbyVisionProfile, out.DolbyVisionCompatibilityID = 8, t.Compat
	out.DolbyVisionVersion = "1.0"
	out.ProbedDolbyVisionProfile = nil
	out.DolbyVisionConfigurationPresent = &yes
	out.DolbyVisionBLPresent, out.DolbyVisionELPresent, out.DolbyVisionRPUPresent = &yes, &no, &yes
	out.DolbyVisionBLCompatibilityIDPresent = &yes
	out.CodecTag = "hvc1"
	if t.Compat == 4 {
		out.ColorTransfer = "arib-std-b67"
		out.HDR10Plus = nil
	} else {
		out.ColorTransfer = "smpte2084"
	}
	if !strings.HasPrefix(out.CodecString, "hvc1.") {
		out.CodecString = ""
	}
	return out
}

// OutputDV81 describes a delivered profile 8.1 stream in manifests and client
// profile checks without changing the source facts used to build the FFmpeg
// command.
func OutputDV81(v *core.StreamInfo) core.StreamInfo {
	return outputDolbyVision(v, dvTarget{Compat: 1, Base: rangeHDR10})
}

// OutputDolbyVision describes the profile 8 stream an encode retains for v:
// 8.1 for HDR10-base sources and 8.4 for HLG-base sources. It reports false
// when v has no retainable target.
func OutputDolbyVision(v *core.StreamInfo) (core.StreamInfo, bool) {
	t, ok := dvTargetFor(v)
	if !ok {
		return core.StreamInfo{}, false
	}
	return outputDolbyVision(v, t), true
}

// DolbyVisionRetentionCompat reports the profile 8 compatibility ID an encode
// retains for v (1 or 4), and false when v has no retainable target.
func DolbyVisionRetentionCompat(v *core.StreamInfo) (int, bool) {
	t, ok := dvTargetFor(v)
	if !ok {
		return 0, false
	}
	return t.Compat, true
}

func replaceDVFile(path string, write func(io.Writer) error) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".dovi-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	writeErr := write(tmp)
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// canConvertDV81 requires a variant declaration and honors the same player
// quirks as a native 8.1 source. A generic Dolby Vision flag or a registry's
// profile 8 alone does not identify the supported variant.
//
// It gates the copied-stream conversion: a client that can already play
// profile 7 keeps direct play, so only clients that declared 8.1 (and cannot
// take 7) get a rewritten remux.
func canConvertDV81(v *core.StreamInfo, caps core.ClientCaps, opts core.DecideOptions) bool {
	if !dv7Input(v) || caps.DolbyVisionBaseOnly || caps.ExplicitNoHDR || !caps.DolbyVision ||
		(caps.DVProfilesExplicit && len(caps.DVProfiles) == 0) ||
		(len(caps.DVProfiles) > 0 && !slices.Contains(caps.DVProfiles, 8)) ||
		!opts.DirectStream || (opts.Protocol != "" && opts.Protocol != core.ProtocolHLS && opts.Protocol != core.ProtocolDASH) || caps.Download ||
		(opts.Protocol != core.ProtocolDASH && HLSContainer(caps, "hevc", "aac") != ContainerFMP4) ||
		supportsDVStream(caps, v, true) {
		return false
	}
	declared := caps.DV81Declared
	if len(caps.DVProfileVariants) > 0 {
		declared = slices.Contains(caps.DVProfileVariants, "8.1")
	}
	if !declared {
		return false
	}
	output := OutputDV81(v)
	opts.DirectPlay = false
	caps.DVProfiles = []int{8}
	caps.DVProfileVariants = []string{"8.1"}
	return hdr10BaseReason(&output, caps, opts) == ""
}

// canConvertDV81Encoded gates a re-encode that keeps Dolby Vision in the
// delivered profile 8 variant: DV7 converts to 8.1, existing DV8.1 and DV8.4
// keep their profile/RPU (their base layer is re-encoded). The encoder creates
// new pictures, so the server attaches the RPUs to them; unlike a copy, this
// applies even when the client also accepts profile 7 (it cannot receive 7
// from a new encode). The caller must have selected HEVC and an HDR-preserving
// output.
func canConvertDV81Encoded(v *core.StreamInfo, caps core.ClientCaps, opts core.DecideOptions) bool {
	target, ok := dvTargetFor(v)
	if !ok || caps.DolbyVisionBaseOnly || caps.ExplicitNoHDR || !caps.DolbyVision ||
		(caps.DVProfilesExplicit && len(caps.DVProfiles) == 0) ||
		(len(caps.DVProfiles) > 0 && !slices.Contains(caps.DVProfiles, 8)) ||
		!caps.HDR10 || (len(caps.VideoCodecs) > 0 && !caps.SupportsVideo("hevc")) ||
		(opts.Protocol != "" && opts.Protocol != core.ProtocolHLS && opts.Protocol != core.ProtocolDASH) || caps.Download ||
		(opts.Protocol != core.ProtocolDASH && HLSContainer(caps, "hevc", "aac") != ContainerFMP4) {
		return false
	}
	declared := caps.DV81Declared
	variant := "8.1"
	if target.Compat == 4 {
		declared, variant = caps.DV84Declared, "8.4"
	}
	if len(caps.DVProfileVariants) > 0 {
		declared = slices.Contains(caps.DVProfileVariants, variant)
	}
	if !declared {
		return false
	}
	output := outputDolbyVision(v, target)
	opts.DirectPlay = false
	caps.DVProfiles = []int{8}
	caps.DVProfileVariants = []string{variant}
	if target.Compat == 4 {
		// HLG has no HDR10-base quirk path; mirror the copy rule: the client
		// must accept the 8.4 variant.
		return supportsDVStream(caps, &output, false)
	}
	return hdr10BaseReason(&output, caps, opts) == ""
}

// dv7Input reports a profile 7 stream whose HDR10 base layer and RPU can be
// delivered as single-layer profile 8.1. Profile 7 streams without a
// compatible HDR10 base (profile 7 is always HDR10 in practice) or missing
// layer facts are not converted.
func dv7Input(v *core.StreamInfo) bool {
	t, ok := dvTargetFor(v)
	return ok && v.DolbyVisionProfile == 7 && t.Compat == 1
}

// ensureDV81Init makes the run's init segment declare the target profile 8
// variant before any segment carrying converted or retained RPUs is published. It re-checks the file because
// chunked/re-initialized runs can rewrite the run init after the first patch.
func (s *Session) ensureDV81Init(r *run) (dv81Init, error) {
	initName := r.spec.InitName
	if r.spec.Protocol == core.ProtocolDASH {
		// A DASH run's muxer writes one init per representation into its run
		// directory; the video representation is always muxer track 0.
		initName = dashInitFile(0)
	}
	initPath := filepath.Join(r.spec.Dir, initName)
	init, err := os.ReadFile(initPath)
	if err != nil {
		return dv81Init{}, err
	}
	entries, err := initSampleEntries(init)
	if err == nil {
		for _, entry := range entries {
			if entry.box.typ != "hvc1" {
				continue
			}
			if _, ok := entry.child(init, "dvvC"); ok {
				cfg, err := dvInitFromInit(init)
				if err != nil {
					return dv81Init{}, err
				}
				r.dvInit = cfg
				return cfg, nil
			}
			break
		}
	}
	level, compat := 0, 1
	if v := r.spec.Info.Video(); v != nil {
		level = v.DolbyVisionLevel
		if t, ok := dvTargetFor(v); ok {
			compat = t.Compat
		}
	}
	config, updated, err := patchDolbyVisionInit(init, level, compat)
	if err != nil {
		return dv81Init{}, err
	}
	if err := replaceDVFile(initPath, func(w io.Writer) error {
		_, err := w.Write(updated)
		return err
	}); err != nil {
		return dv81Init{}, err
	}
	r.dvInit = config
	return config, nil
}

// convertDVSegment edits the RPUs in copied HEVC packets. Each converted RPU
// stays in the same access unit it was read from (sample order), so B-frame
// reorder cannot move metadata between pictures. Encoded streams are handled
// by convertDVEncodedSegment, which matches new pictures by presentation time.
func (s *Session) convertDVSegment(r *run, path string) error {
	if _, err := s.ensureDV81Init(r); err != nil {
		return err
	}
	ctx, cancel := s.dvStopContext()
	defer cancel()
	if err := convertDV81Segment(ctx, s.m.runner, s.hardware().doviTool, path, r.dvInit); err != nil {
		return fmt.Errorf("transcode: convert Dolby Vision segment: %w", err)
	}
	return nil
}

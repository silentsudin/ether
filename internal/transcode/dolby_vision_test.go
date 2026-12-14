package transcode

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const timeSecond = time.Second

func testHEVCEntry(w, h int) []byte {
	hvcC := make([]byte, 23)
	hvcC[0] = 1
	hvcC[21] = 3 // 4-byte NAL length prefix
	return mkBox("hvc1", [][]byte{
		make([]byte, 6), u16(1), make([]byte, 16), u16(w), u16(h), make([]byte, 50),
		mkBox("hvcC", hvcC),
	}...)
}

func TestPatchDV81Init(t *testing.T) {
	init := testInit("vide", 90000, 0, testHEVCEntry(3840, 2160))
	cfg, updated, err := patchDV81Init(init, 6)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.track != 1 || cfg.nalLength != 4 || cfg.timescale != 90000 {
		t.Fatalf("config = %+v", cfg)
	}
	if !bytes.Contains(updated, []byte("dvvC")) {
		t.Fatal("patched init has no dvvC")
	}
	if !bytes.Contains(updated, []byte("dby1")) {
		t.Fatal("patched init has no dby1 compatible brand")
	}
	idx := bytes.Index(updated, []byte("dvvC"))
	if idx < 4 {
		t.Fatalf("dvvC position %d", idx)
	}
	p := updated[idx+4 : idx+4+24]
	// DOVIDecoderConfigurationRecord: version 1.0, profile 8, level 6,
	// rpu present, EL absent, BL present, HDR10 compatibility id 1.
	if p[0] != 1 || p[1] != 0 || p[2] != 8<<1|6>>5 || p[3] != 6<<3|5 || p[4] != 1<<4 {
		t.Fatalf("dvvC record = %x", p[:5])
	}
	got, err := dvInitFromInit(updated)
	if err != nil || got.track != 1 || got.timescale != 90000 {
		t.Fatalf("dvInitFromInit = %+v, %v", got, err)
	}

	// Replacing an existing profile 7 dvcC as well as an existing dvvC.
	for _, typ := range []string{"dvcC", "dvvC"} {
		old := make([]byte, 24)
		old[2], old[3], old[4] = 7<<1, 6<<3|5, 6<<4
		entry := mkBox("hvc1", [][]byte{
			make([]byte, 6), u16(1), make([]byte, 16), u16(3840), u16(2160), make([]byte, 50),
			mkBox("hvcC", func() []byte { h := make([]byte, 23); h[0] = 1; h[21] = 3; return h }()),
			mkBox(typ, old),
		}...)
		in := testInit("vide", 90000, 0, entry)
		_, out, err := patchDV81Init(in, 6)
		if err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		if bytes.Count(out, []byte("dvcC")) != 0 || bytes.Count(out, []byte("dvvC")) != 1 {
			t.Fatalf("%s was not replaced by a single dvvC", typ)
		}
	}

	// An enhancement-layer configuration and older DV boxes are dropped from
	// the rebuilt sample entry, leaving the base-layer children plus dvvC.
	e := mkBox("hvc1", [][]byte{
		make([]byte, 6), u16(1), make([]byte, 16), u16(3840), u16(2160), make([]byte, 50),
		mkBox("hvcC", func() []byte { h := make([]byte, 23); h[0] = 1; h[21] = 3; return h }()),
		mkBox("hvcE", make([]byte, 8)),
		mkBox("dvwC", make([]byte, 24)),
	}...)
	in := testInit("vide", 90000, 0, e)
	_, out, err := patchDV81Init(in, 6)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte("hvcE")) || bytes.Contains(out, []byte("dvwC")) || bytes.Count(out, []byte("dvvC")) != 1 {
		t.Fatalf("sample entry rebuild left EL/old DV boxes: %x", out)
	}

	for _, level := range []int{0, 64} {
		if _, _, err := patchDV81Init(init, level); err == nil {
			t.Fatalf("level %d accepted", level)
		}
	}
	if _, _, err := patchDV81Init(testVideoInit(1920, 1080), 6); err == nil {
		t.Fatal("avc1 init accepted for DV conversion")
	}
}

func TestEnsureDV81InitIsIdempotentAndRechecks(t *testing.T) {
	dir := t.TempDir()
	initPath := filepath.Join(dir, "init-1.mp4")
	init := testInit("vide", 90000, 0, testHEVCEntry(3840, 2160))
	if err := os.WriteFile(initPath, init, 0600); err != nil {
		t.Fatal(err)
	}
	s := &Session{}
	info := core.MediaInfo{Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, DolbyVision: true, DolbyVisionProfile: 7, DolbyVisionLevel: 6}}}
	r := &run{spec: runSpec{Dir: dir, InitName: "init-1.mp4", Info: info}}
	cfg, err := s.ensureDV81Init(r)
	if err != nil || cfg.track != 1 {
		t.Fatalf("first ensure = %+v, %v", cfg, err)
	}
	first, _ := os.ReadFile(initPath)
	// A second call notices the existing dvvC and does not rewrite the file.
	if err := os.WriteFile(initPath, first, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ensureDV81Init(r); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(initPath)
	if !bytes.Equal(first, second) {
		t.Fatal("idempotent ensure rewrote the init")
	}
	// A chunked re-initialization can overwrite the run init; ensure repairs it.
	if err := os.WriteFile(initPath, init, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ensureDV81Init(r); err != nil {
		t.Fatal(err)
	}
	repaired, _ := os.ReadFile(initPath)
	if !bytes.Contains(repaired, []byte("dvvC")) {
		t.Fatal("reinitialized init was not patched")
	}
}

type fakeDOVIRunner struct {
	calls   []string
	mode    []byte
	l5      string
	export  bool
	editor  bool
	failRun error
}

func (f *fakeDOVIRunner) Start(Command) (Process, error) { return nil, errors.New("not used") }

func (f *fakeDOVIRunner) Run(_ context.Context, cmd Command) error {
	if f.failRun != nil {
		return f.failRun
	}
	f.calls = append(f.calls, strings.Join(cmd.Args, " "))
	arg := func(flag string) string {
		for i := 0; i+1 < len(cmd.Args); i++ {
			if cmd.Args[i] == flag {
				return cmd.Args[i+1]
			}
		}
		return ""
	}
	switch {
	case len(cmd.Args) > 0 && cmd.Args[0] == "export":
		f.export = true
		out := strings.TrimPrefix(arg("-d"), "level5=")
		return os.WriteFile(out, []byte(f.l5), 0600)
	case len(cmd.Args) > 0 && cmd.Args[0] == "editor":
		f.editor = true
		f.mode, _ = os.ReadFile(arg("-j"))
		in, err := os.ReadFile(arg("-i"))
		if err != nil {
			return err
		}
		return os.WriteFile(arg("-o"), in, 0600)
	}
	return errors.New("unexpected command")
}

func TestConvertRPUsScaledRewritesL5(t *testing.T) {
	dir := t.TempDir()
	var input bytes.Buffer
	for _, unit := range [][]byte{{0x19, 0x01, 0x02}, {0x19, 0x03, 0x04}} {
		input.Write(rpuStart)
		input.Write(unit)
	}
	f := &fakeDOVIRunner{l5: `{"mode":0,"remove_cmv4":false,"remove_mapping":false,"active_area":{"crop":true,"presets":[{"id":0,"left":0,"right":0,"top":276,"bottom":276}],"edits":{"0-1":0}}}`}
	got, err := convertRPUsScaled(context.Background(), f, "dovi_tool", dir, input.Bytes(), 2, 1920, 1080, 0.5, 0.5)
	if err != nil {
		t.Fatal(err)
	}
	if !f.export || !f.editor {
		t.Fatalf("calls = %v", f.calls)
	}
	if len(got) != 2 || !bytes.Equal(got[0][:2], []byte{0x7c, 0x01}) || !bytes.Equal(got[0][2:], []byte{0x19, 0x01, 0x02}) {
		t.Fatalf("converted = %x", got)
	}
	var cfg struct {
		Mode       int `json:"mode"`
		ActiveArea struct {
			Crop    bool `json:"crop"`
			Presets []struct {
				Left, Right, Top, Bottom int
			} `json:"presets"`
		} `json:"active_area"`
	}
	if err := json.Unmarshal(f.mode, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != 2 || cfg.ActiveArea.Crop || len(cfg.ActiveArea.Presets) != 1 {
		t.Fatalf("editor config = %s", f.mode)
	}
	p := cfg.ActiveArea.Presets[0]
	if p.Top != 138 || p.Bottom != 138 || p.Left != 0 || p.Right != 0 {
		t.Fatalf("scaled active area = %+v", p)
	}

	// Unscaled conversion uses the plain mode-2 path without an L5 export.
	f2 := &fakeDOVIRunner{}
	if _, err := convertRPUsScaled(context.Background(), f2, "dovi_tool", dir, input.Bytes(), 2, 3840, 2160, 1, 1); err != nil {
		t.Fatal(err)
	}
	if f2.export || !f2.editor {
		t.Fatalf("unscaled calls = %v", f2.calls)
	}
	var plain struct {
		Mode int `json:"mode"`
	}
	if err := json.Unmarshal(f2.mode, &plain); err != nil || plain.Mode != 2 {
		t.Fatalf("plain config = %s, %v", f2.mode, err)
	}
}

func syntheticDVVFragment(t *testing.T, sample []byte, tfdt uint64, cto uint32) []byte {
	t.Helper()
	trunPayload := bytes.Join([][]byte{
		u32(1),    // sample_count
		u32(0),    // data_offset, patched below
		u32(3000), // duration in 90 kHz ticks
		u32(uint32(len(sample))),
		u32(cto),
	}, nil)
	tfhd := mkFullBox("tfhd", 0, 0x020000, u32(1))
	tfdtBox := mkFullBox("tfdt", 1, 0, u64(tfdt))
	moof := func(offset uint32) []byte {
		p := append([]byte{}, trunPayload...)
		binary.BigEndian.PutUint32(p[4:8], offset)
		return mkBox("moof", mkFullBox("mfhd", 0, 0, u32(0)), mkBox("traf", tfhd, tfdtBox, mkFullBox("trun", 0, 0x000b01, p)))
	}
	m := moof(0)
	m = moof(uint32(len(m) + 8))
	return append(m, mkBox("mdat", sample)...)
}

func TestConvertDVEncodedSegmentInjectsRPU(t *testing.T) {
	dir := t.TempDir()
	init := testInit("vide", 90000, 0, testHEVCEntry(3840, 2160))
	initPath := filepath.Join(dir, "init-1.mp4")
	if err := os.WriteFile(initPath, init, 0600); err != nil {
		t.Fatal(err)
	}
	nal := []byte{0x26, 0x01, 0xaa} // IDR_W_RADL, no RPU yet
	sample := append(u32(uint32(len(nal))), nal...)
	seg := syntheticDVVFragment(t, sample, 90000, 0) // PTS 1.0s
	segPath := filepath.Join(dir, "seg.m4s")
	if err := os.WriteFile(segPath, seg, 0600); err != nil {
		t.Fatal(err)
	}
	info := core.MediaInfo{Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, DolbyVision: true, DolbyVisionProfile: 7, DolbyVisionLevel: 6}}}
	r := &run{
		spec: runSpec{Dir: dir, InitName: "init-1.mp4", Info: info, Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "hevc", Container: ContainerFMP4, ConvertDolbyVision: true}},
		dv:   &dvRun{changed: make(chan struct{}), rpus: []dvRPUEntry{{pts: 1_000_000_000, nal: []byte{0x7c, 0x01, 0x19, 0x77, 0x88}}}, lastPTS: 1_000_000_000, consumed: 1_000_000_000},
	}
	s := &Session{}
	if err := s.convertDVEncodedSegment(r, segPath, context.Background()); err != nil {
		t.Fatal(err)
	}
	// Init now declares DV8.1.
	patched, _ := os.ReadFile(initPath)
	if !bytes.Contains(patched, []byte("dvvC")) {
		t.Fatal("init not patched")
	}
	// Fragment carries both the original VCL and the injected RPU.
	out, _ := os.ReadFile(segPath)
	wantRPU := []byte{0x7c, 0x01, 0x19, 0x77, 0x88}
	idx := bytes.Index(out, wantRPU)
	if idx < 0 {
		t.Fatalf("injected RPU not found in %x", out)
	}
	// RPU NAL is last in the sample: after the original VCL, immediately
	// before the end of mdat.
	if idx+len(wantRPU) != len(out) {
		t.Fatalf("RPU NAL is not the last sample unit (offset %d of %d)", idx, len(out))
	}
	// The rewritten sample's length prefix includes the RPU NAL.
	rpuLen := len(wantRPU)
	vclLen := len(nal)
	if !bytes.Contains(out, append(append(u32(uint32(vclLen)), nal...), append(u32(uint32(rpuLen)), wantRPU...)...)) {
		t.Fatalf("rewritten sample lacks VCL+RPU length prefixes: %x", out)
	}
}

func TestDVSidecarArgs(t *testing.T) {
	info := core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, DolbyVision: true, DolbyVisionProfile: 7, DolbyVisionLevel: 6}}}
	spec := runSpec{
		Input: "http://127.0.0.1/src/file.mkv", Info: info, Protocol: core.ProtocolHLS,
		Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "hevc", Container: ContainerFMP4, ConvertDolbyVision: true, AudioCopy: true, AudioStream: 1},
		Start:    3 * timeSecond, Dir: t.TempDir(),
	}
	spec.Info.Duration = 10 * timeSecond
	args, err := dvSidecarArgs(spec)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"-c:v copy", "-tag:v hev1", "-use_editlist 0", "-frag_duration 2000000", "-ss 3", "-start_at_zero -copyts", "pipe:1"} {
		if !strings.Contains(joined, want) {
			t.Errorf("sidecar args lack %q: %s", want, joined)
		}
	}
	for _, mod := range []func(*runSpec){
		func(s *runSpec) { s.Decision.VideoCopy = true },
		func(s *runSpec) { s.LiveInput = true },
		func(s *runSpec) { s.ArchiveInput = true },
		func(s *runSpec) { s.RampClock = true },
		func(s *runSpec) { s.Decision.VideoCodec = "h264" },
		func(s *runSpec) { s.Decision.Container = ContainerMatroska },
	} {
		c := spec
		mod(&c)
		if _, err := dvSidecarArgs(c); err == nil {
			t.Errorf("sidecar args accepted %+v", c)
		}
	}
}

func TestDolbyVisionRetentionTargets(t *testing.T) {
	cases := []struct {
		name       string
		info       core.MediaInfo
		compat     int
		base       string
		wantTarget bool
	}{
		{"DV7 FEL", dv7QualityInfo(2160), 1, rangeHDR10, true},
		{"DV8.1", dv8QualityInfo(1, 1080), 1, rangeHDR10, true},
		{"DV8.4", dv8QualityInfo(4, 1080), 4, rangeHLG, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target, ok := dvTargetFor(tc.info.Video())
			if ok != tc.wantTarget || target.Compat != tc.compat || target.Base != tc.base {
				t.Fatalf("target = %+v ok=%v, want compat %d base %q", target, ok, tc.compat, tc.base)
			}
			if compat, ok := DolbyVisionRetentionCompat(tc.info.Video()); !ok || compat != tc.compat {
				t.Fatalf("compat = %d ok=%v", compat, ok)
			}
			out, ok := OutputDolbyVision(tc.info.Video())
			if !ok || out.DolbyVisionProfile != 8 || out.DolbyVisionCompatibilityID != tc.compat || out.CodecTag != "hvc1" {
				t.Fatalf("output = %+v ok=%v", out, ok)
			}
			if tc.compat == 4 && out.ColorTransfer != "arib-std-b67" {
				t.Fatalf("8.4 transfer = %q", out.ColorTransfer)
			}
			if tc.compat == 1 && out.ColorTransfer != "smpte2084" {
				t.Fatalf("8.1 transfer = %q", out.ColorTransfer)
			}
		})
	}
	for _, info := range []core.MediaInfo{
		func() core.MediaInfo {
			i := dv7QualityInfo(2160)
			i.Streams[0].DolbyVisionProfile, i.Streams[0].DolbyVisionCompatibilityID = 8, 2
			return i
		}(),
		func() core.MediaInfo { i := dv7QualityInfo(2160); i.Streams[0].DolbyVision = false; return i }(),
		func() core.MediaInfo {
			i := dv8QualityInfo(4, 1080)
			i.Streams[0].ColorTransfer = "smpte2084"
			return i
		}(),
	} {
		if _, ok := OutputDolbyVision(info.Video()); ok {
			t.Fatalf("non-retainable source accepted: %+v", info.Video())
		}
	}
}

func TestPatchDolbyVisionInitCompat4(t *testing.T) {
	e := mkBox("hvc1", [][]byte{
		make([]byte, 6), u16(1), make([]byte, 16), u16(1920), u16(1080), make([]byte, 50),
		mkBox("hvcC", func() []byte { h := make([]byte, 23); h[0] = 1; h[21] = 3; return h }()),
	}...)
	in := testInit("vide", 90000, 0, e)
	_, out, err := patchDolbyVisionInit(in, 3, 4)
	if err != nil {
		t.Fatal(err)
	}
	idx := bytes.Index(out, []byte("dvvC"))
	if idx < 0 {
		t.Fatal("no dvvC")
	}
	if len(out) < idx+8+24 || out[idx+4+4] != 4<<4 {
		t.Fatalf("dvvC compat byte = %#x, want %#x", out[idx+8], byte(4<<4))
	}
	if _, _, err := patchDolbyVisionInit(in, 3, 2); err == nil {
		t.Fatal("invalid compatibility ID accepted")
	}
}

func TestDVFindLockedCoversVFRGapAndTailFill(t *testing.T) {
	nal := func(b byte) []byte { return []byte{0x7c, 0x01, b} }
	d := &dvRun{rpus: []dvRPUEntry{
		{pts: 0, nal: nal(1)}, {pts: 41666667, nal: nal(2)},
		// A two-frame VFR gap, like trailing frames beyond an edit-list duration.
		{pts: 166666667, nal: nal(3)}, {pts: 291666667, nal: nal(4)},
	}}
	cases := []struct {
		pts  int64
		want byte
	}{
		{0, 1}, {41666667, 2}, {145000000, 3}, {170000000, 3}, {208333334, 3}, {280000000, 4}, {300000000, 4}, {340000000, 4},
	}
	for _, tc := range cases {
		got, err := d.findLocked(tc.pts)
		if err != nil || len(got) != 3 || got[2] != tc.want {
			t.Errorf("findLocked(%d) = %v, %v; want rpu %d", tc.pts, got, err, tc.want)
		}
	}
	if _, err := d.findLocked(600000000); err == nil {
		t.Fatal("findLocked accepted a timestamp far outside the source RPU range")
	}
}

func TestDASHDolbyVisionMPDSignaling(t *testing.T) {
	for _, tc := range []struct {
		name       string
		info       core.MediaInfo
		codec      string
		transfer   string
		profile    string
		transferID int
	}{
		{"DV8.1", dv8QualityInfo(1, 1080), "dvh1.08.06/db1p", "PQ", "db1p", 16},
		{"DV8.4", dv8QualityInfo(4, 1080), "dvh1.08.06/db4h", "HLG", "db4h", 18},
		{"DV7", dv7QualityInfo(2160), "dvh1.08.06/db1p", "PQ", "db1p", 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := core.Decision{Kind: core.DecisionTranscode, VideoCodec: "hevc", AudioCodec: "aac", AudioCopy: true, AudioStream: 1,
				Container: ContainerFMP4, ConvertDolbyVision: true, MaxHeight: 720, BitrateKbps: 4000}
			reps := dashReps(tc.info, d)
			if len(reps) < 2 || reps[0].Kind != "video" {
				t.Fatalf("reps = %+v", reps)
			}
			v := reps[0]
			if v.SupplementalCodecs != "dvh1.08.06" || v.SupplementalProfiles != tc.profile || v.TransferCharacteristics != tc.transferID {
				t.Fatalf("DV DASH rep = %+v", v)
			}
			mpd := string(renderMPD(20*time.Second, 2*time.Second, "init.mp4", "media.m4s", reps))
			for _, want := range []string{
				`xmlns:scte214="urn:scte:dash:scte214-extensions"`,
				`scte214:supplementalCodecs="dvh1.08.06"`,
				`scte214:supplementalProfiles="` + tc.profile + `"`,
				`schemeIdUri="urn:mpeg:mpegB:cicp:MatrixCoefficients" value="9"`,
				`schemeIdUri="urn:mpeg:mpegB:cicp:ColourPrimaries" value="9"`,
				fmt.Sprintf(`schemeIdUri="urn:mpeg:mpegB:cicp:TransferCharacteristics" value="%d"`, tc.transferID),
			} {
				if !strings.Contains(mpd, want) {
					t.Errorf("MPD lacks %q:\n%s", want, mpd)
				}
			}
			if strings.Contains(mpd, "scte214") && strings.Contains(mpd, "dvh1") && strings.Contains(mpd, "db4h") && tc.profile == "db1p" {
				t.Fatal("8.1 MPD advertised db4h")
			}
			// Without conversion there is no DV signalling.
			plain := d
			plain.ConvertDolbyVision = false
			plainMPD := string(renderMPD(20*time.Second, 2*time.Second, "init.mp4", "media.m4s", dashReps(tc.info, plain)))
			if strings.Contains(plainMPD, "scte214") || strings.Contains(plainMPD, "dvh1") || strings.Contains(plainMPD, "EssentialProperty") {
				t.Fatalf("plain MPD advertised DV:\n%s", plainMPD)
			}
		})
	}
}

func TestDASHCopiedDolbyVisionMPDSignaling(t *testing.T) {
	for _, tc := range []struct {
		name     string
		info     core.MediaInfo
		profile  string
		transfer int
	}{
		{"DV8.1-copy", dv8QualityInfo(1, 1080), "db1p", 16},
		{"DV8.4-copy", dv8QualityInfo(4, 1080), "db4h", 18},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, AudioStream: 1, AudioCodec: "aac", Container: ContainerFMP4}
			reps := dashReps(tc.info, d)
			if len(reps) < 2 || reps[0].SupplementalProfiles != tc.profile || reps[0].TransferCharacteristics != tc.transfer || reps[0].SupplementalCodecs != "dvh1.08.06" {
				t.Fatalf("copied DV DASH rep = %+v", reps[0])
			}
			mpd := string(renderMPD(20*time.Second, 2*time.Second, "init.mp4", "media.m4s", reps))
			if !strings.Contains(mpd, `scte214:supplementalProfiles="`+tc.profile+`"`) || !strings.Contains(mpd, `scte214:supplementalCodecs="dvh1.08.06"`) {
				t.Fatalf("copied DV MPD lacks signalling:\n%s", mpd)
			}
			// A copied profile 7 stream is not advertised as profile 8.
			dv7 := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, AudioStream: 1, AudioCodec: "aac", Container: ContainerFMP4}
			for _, r := range dashReps(dv7QualityInfo(2160), dv7) {
				if r.SupplementalCodecs != "" {
					t.Fatalf("copied DV7 rep advertised %+v", r)
				}
			}
		})
	}
}

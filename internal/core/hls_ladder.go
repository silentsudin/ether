package core

import "net/http"

// HLSRung is one variant of an adaptive HLS/DASH ladder. All rungs of a
// session share deterministic segment numbering over one segment timeline:
// segment N covers the same media on every rung.
type HLSRung struct {
	// ID is the rung's URL component: session/{id}/{ID}/index.m3u8. The
	// primary rung is always "base" (served by the HLSSession methods).
	ID string
	// Bandwidth is the peak bitrate in bits per second (#EXT-X-STREAM-INF
	// BANDWIDTH / DASH Representation bandwidth).
	Bandwidth int
	// AverageBandwidth is the average bitrate in bits per second.
	AverageBandwidth int
	// Explicit quality metadata uses bits/second and describes intended output.
	VideoCopy        bool
	VideoBitrate     int
	PeakVideoBitrate int
	Codec            string
	DynamicRange     string
	Width            int
	Height           int
	// Codecs is the planned RFC 6381 string; it may contain estimates.
	Codecs             string
	SupplementalCodecs string
	// OutputCodecs is read from an actually produced init segment; empty until known.
	OutputCodecs        string
	OutputAudioChannels int
	FrameRate           float64
}

// HLSPlaylistToucher is an HLSSession that records a client's manifest
// request as playback activity, so an encoder held for a paused but still
// polling viewer is not reclaimed as abandoned.
type HLSPlaylistToucher interface {
	TouchPlaylist()
}

// HLSLadderSession is an HLSSession that can serve a multi-rung ABR
// ladder. Encoding begins when a client requests a rendition. A switch
// retains the previous encoder only until its replacement publishes the
// requested segment; no unused rung has a persistent encoder.
type HLSLadderSession interface {
	HLSSession
	// Rungs lists the ladder, highest first; Rungs()[0] is "base".
	Rungs() []HLSRung
	// ServeRungPlaylist writes rung's media playlist.
	ServeRungPlaylist(w http.ResponseWriter, r *http.Request, rung string)
	// ServeRungSegment writes segment n of rung (InitSegment numbering as
	// in ServeSegment: the caller passes the parsed segment number).
	ServeRungSegment(w http.ResponseWriter, r *http.Request, rung string, n int)
}

// HLSSDRFallbackSession exposes the SDR rung an HDR master lists last, so an
// AVPlayer on an SDR output can select it. ok is false for SDR sessions.
type HLSSDRFallbackSession interface {
	SDRFallbackRung() (HLSRung, bool)
}

// AdaptiveHLSSession exposes the renditions that may share a player-driven master.
// A nil slice means adaptive delivery was not requested.
type AdaptiveHLSSession interface {
	AdaptiveRungs() []HLSRung
}

// GoodputSession is a session that measures client delivery goodput.
type GoodputSession interface {
	// GoodputKbps is the rolling segment-delivery estimate; 0 unknown.
	GoodputKbps() int
}

// HLSIndependentSegments is an optional, session-wide guarantee that every
// segment in every advertised rendition is independently decodable. A
// session must not implement it as true unless it can prove that guarantee for
// copied media, all encoder paths, and every rung it actually advertises.
type HLSIndependentSegments interface {
	IndependentSegments() bool
}

// QualityVariant pins a policy-checked explicit rendition to its encode decision.
// It is trusted host composition, never a client-supplied encode plan.
type QualityVariant struct {
	Rung       HLSRung
	Decision   Decision
	StepHeight int
}

type QualityLimitation struct {
	Height int    `json:"height"`
	Reason string `json:"reason"`
}

package mediatest

import (
	_ "embed"
	"slices"
)

// ffmpegOpusWebM is WaxFlow's ffmpeg WebM fixture (its
// oracletest/testdata/real/mka-length-opus.webm): half a second of a
// synthesized stereo sine, libopus in WebM as ffmpeg writes it (CodecDelay,
// negative timestamps, DiscardPadding). WaxFlow's own muxer writes other
// bytes for the same packets, so a remux of it shows. Nothing in it is a real
// recording.
//
//go:embed testdata/ffmpeg-opus.webm
var ffmpegOpusWebM []byte

// FFmpegOpusWebM returns a copy of the ffmpeg WebM fixture.
func FFmpegOpusWebM() []byte { return slices.Clone(ffmpegOpusWebM) }

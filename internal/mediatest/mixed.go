package mediatest

import (
	_ "embed"
	"slices"
)

// concatRatesMP3 is two MP3s of synthesized sines, 1 s at 44.1 kHz and 128 kb/s
// and 8 s at 24 kHz and 8 kb/s, stereo, joined by ffmpeg's concat demuxer with a
// stream copy. ffmpeg writes one Xing frame for the two, which counts all their
// frames and does not say that they are of two lengths, so the file states 9.79 s
// and plays 9.07, and its first file alone seems cut short. Nothing here writes
// such a head. Nothing in it is a real recording.
//
//go:embed testdata/concat-rates.mp3
var concatRatesMP3 []byte

// ConcatRatesMP3 returns a copy of the ffmpeg concat fixture.
func ConcatRatesMP3() []byte { return slices.Clone(concatRatesMP3) }

// The ffmpeg concat fixture's shape: the samples its head states, those that
// play at the first file's 44.1 kHz, and the byte the second file begins at.
const (
	ConcatRatesStated int64 = 431616
	ConcatRatesPlayed int64 = 399806
	ConcatRatesOffset int64 = 17179
)

// brokenChapterMP3 is three MP3s of synthesized sines that ffmpeg wrote, mono: the
// first 4031 bytes of one of 3 s at 48 kHz and 32 kb/s, a download that broke off
// inside a frame, then 1 s at 22.05 kHz and 8 kb/s and 1 s at 48 kHz, put together
// with cat. They are fewer bytes than the first one's head states, and WaxFlow's walk
// then puts how short that is at the end of the file. Nothing here writes a head it
// reads so. Nothing in it is a real recording.
//
//go:embed testdata/broken-chapter.mp3
var brokenChapterMP3 []byte

// BrokenChapterMP3 returns a copy of the broken-off download fixture, or of the same
// one broken off where a frame ends.
func BrokenChapterMP3(onAFrame bool) []byte {
	if onAFrame {
		return slices.Concat(brokenChapterMP3[:3980], brokenChapterMP3[4031:])
	}
	return slices.Clone(brokenChapterMP3)
}

// ripIntroAAC is WaxFlow's rip fixture (its
// oracletest/testdata/real/rip-intro.aac): a synthesized 0.7 s announcement in
// 22.05 kHz mono ADTS, and the 44.1 kHz stereo stream behind it, entered inside a
// frame as a listener's connection is. Nothing in it is a real recording.
//
//go:embed testdata/rip-intro.aac
var ripIntroAAC []byte

// RipIntroAAC returns a copy of the rip fixture.
func RipIntroAAC() []byte { return slices.Clone(ripIntroAAC) }

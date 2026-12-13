package mediatest

import (
	_ "embed"
	"slices"
)

// chainedOpus is WaxFlow's liquidsoap fixture (its
// oracletest/testdata/real/opus-liquidsoap-file.opus): liquidsoap's
// output.file(%opus) over two synthesized sines, 440 Hz for 0.5 s and then
// 660 Hz for 0.4 s, written as one chained Ogg Opus file, as a recording of a
// stream is: every track a link of its own, opening with its own head. Its
// first link holds headers alone, which the engine reads as a note and plays
// past. Nothing in it is a real recording.
//
//go:embed testdata/chained.opus
var chainedOpus []byte

// ChainedOpus returns a copy of the chained Ogg Opus fixture.
func ChainedOpus() []byte { return slices.Clone(chainedOpus) }

// ChainedOpusSamples is what a decode of every link delivers at 48 kHz, the
// count WaxFlow's own real-file test holds the engine and WaxLabel to.
const ChainedOpusSamples int64 = 34560

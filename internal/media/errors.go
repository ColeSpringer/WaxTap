package media

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	wferr "github.com/colespringer/waxflow/waxerr"

	"github.com/colespringer/waxtap/v3/internal/tempfile"
	"github.com/colespringer/waxtap/v3/waxerr"
)

// Two packages are named waxerr here: wferr is WaxFlow's error *codes*, waxerr is
// WaxTap's own sentinels. This file is the translation between them.

// mixedWidthsMark is in WaxFlow's refusal to change the channel count of files
// joined of several, which has no code of its own. It answers with the count the
// first has, where a caller who asked for a fold wants the way to one.
const mixedWidthsMark = "joins streams of different channel counts"

// classifyEngineError maps a WaxFlow failure onto the WaxTap sentinel that gives
// it the right exit code, and returns err unchanged for anything WaxTap has no
// mapping for.
//
// Without it only demuxer-open failures were classified, so an encoder-side
// refusal (a 6-channel ALAC spec) fell through to exit 1 / code "error" while
// every other unsupported-spec case in the CLI exits 2. The mapping is checked
// against WaxFlow's own ExitContract so the two taxonomies agree rather than
// merely resemble each other:
//
//	CodeUnsupportedFormat                    unsupported  ErrIncompatibleSpec   exit 2
//	CodeUnsupportedSource                    unsupported  ErrUnsupportedInput   exit 2
//	CodeMalformedInput                       malformed    ErrUnsupportedInput   exit 2
//	CodeInvalidRequest, CodePayloadTooLarge  invalid      ErrIncompatibleSpec   exit 2
//	CodeSourceUnreadable                     io           *fs.PathError         exit 10
//	CodeOutputUnwritable                     io           *tempfile.OutputError exit 10
//	CodeCanceled                             canceled     context.Canceled      exit 130
//	everything else                          -            unmapped              exit 1
//
// A span that outruns its source arrives under one of three codes, which say
// whose length was wrong. CodeMalformedInput is a length the file stated and
// the run held it to: the damaged file it is, at exit 2 with no PathError.
// CodeInvalidRequest is a slice built blind, over a track whose length nothing
// measured. WaxTap builds its slices in compose and RenderSpan, both over
// a measured length wherever the headers only claim one, so the blind arm
// stays in the table because WaxFlow can still raise it and nothing here
// produces it. CodeInternal is a length MeasureLength counted by decoding this
// same source (Measured.Counted: WMA Pro, Voice, Lossless), which a second
// decode then failed to deliver. That is the engine disagreeing with itself,
// not a statement about the file or the request, so it stays unmapped at exit
// 1 with every other internal failure: calling it bad input would send the
// user to repair a file the first decode read whole.
//
// CodeUnsupportedFormat is WaxFlow's "the file is fine and this build is not":
// a codec it has no decoder for, a channel configuration outside its scope, a
// spec its encoders cannot produce. It maps to the spec sentinel here, the
// half only this function can reach, and classifyInputError keeps the input
// half for the sites that can only be reading. CodeMalformedInput is the file
// deviating from its own format (truncated, inconsistent, out of range), which
// no request can convert away, so it is an unsupported input wherever it
// surfaces: a damaged file handed to a transcode is a statement about the file,
// not about the spec. The two codes were one until WaxFlow split them, and
// TestEngineErrorMappingCoversExitContract holds this table to the next split.
//
// The two I/O codes are I/O in WaxFlow's taxonomy, not "unsupported", and they
// stay that way here: a genuine read failure (a bad disk, a file truncated
// mid-read) is not an invalid request, and the exit code is the contract.
// CodeNotFound comes only from WaxFlow's HTTP client and CodeOverloaded from a
// server WaxTap does not run, so both are deliberately unmapped.
//
// input and output name the files for the I/O cases; an empty one leaves the
// error unmapped rather than reporting a path error with no path.
func classifyEngineError(err error, input, output string) error {
	if err == nil {
		return nil
	}
	switch wferr.CodeOf(err) {
	case wferr.CodeUnsupportedFormat, wferr.CodeInvalidRequest, wferr.CodePayloadTooLarge:
		if strings.Contains(err.Error(), mixedWidthsMark) {
			return fmt.Errorf("%w: the streams joined into the input differ in channel count, so no one downmix is right for them all: convert it to a lossless file without --downmix, then downmix that", waxerr.ErrIncompatibleSpec)
		}
		return fmt.Errorf("%w: %v", waxerr.ErrIncompatibleSpec, err)
	case wferr.CodeUnsupportedSource, wferr.CodeMalformedInput:
		return fmt.Errorf("%w: %v", waxerr.ErrUnsupportedInput, err)
	case wferr.CodeSourceUnreadable:
		if input == "" {
			return err
		}
		return &fs.PathError{Op: "read", Path: input, Err: err}
	case wferr.CodeOutputUnwritable:
		if output == "" {
			return err
		}
		return tempfile.WrapOutput("write", &fs.PathError{Op: "write", Path: output, Err: err})
	case wferr.CodeCanceled:
		// CodeOf folds a context error in the chain into this code, in which case the
		// error already reports the cancellation; an explicitly coded one does not.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return fmt.Errorf("%w: %v", context.Canceled, err)
	}
	return err
}

// classifyInputError is classifyEngineError for operations that can only fail on
// the input: probing, demuxer open, and analysis. It defaults to
// ErrUnsupportedInput, which is what those call sites already carried, so an
// unclassified failure there stays a statement about the file rather than
// falling through to exit 1.
//
// The default also covers CodeUnsupportedSource, the refusal a source that is
// not a regular file comes back with (a directory, FIFO, device, or socket).
// WaxTap reads regular files only, and the refusal already names which kind
// the path is, so it goes out as bad input with the engine's own wording.
//
// The default also covers CodeUnsupportedFormat, which at a site that only reads
// is the input side of WaxFlow's "unsupported": a codec this build has no
// decoder for, a channel configuration outside its scope. An encoder refusing a
// spec carries the same code and cannot reach a site that never encodes, so the
// default loses nothing. Malformed bytes carried that code too until WaxFlow
// split CodeMalformedInput out of it; classifyEngineError maps that one to the
// input sentinel for every site now, and it lands here by the same default.
//
// It names the codes it delegates rather than testing whether the delegate
// changed the error: classifyEngineError deliberately returns some errors
// untouched (an I/O code with no path to name, a cancellation that already reports
// itself), and an identity test would then wrap a cancellation as bad input and
// sever errors.Is with it.
func classifyInputError(err error, input string) error {
	if err == nil {
		return nil
	}
	switch wferr.CodeOf(err) {
	case wferr.CodeCanceled, wferr.CodeInvalidRequest, wferr.CodePayloadTooLarge:
		return classifyEngineError(err, input, "")
	case wferr.CodeSourceUnreadable:
		// With no path there is no path error to build, so it falls to the default:
		// still exit 2, which is where these sites have always put it.
		if input != "" {
			return classifyEngineError(err, input, "")
		}
	}
	return fmt.Errorf("%w: %v", waxerr.ErrUnsupportedInput, err)
}

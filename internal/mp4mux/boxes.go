package mp4mux

import "github.com/a840817a/sluice/internal/mp4box"

// The box walker and writer are shared with the other MP4 code.
type (
	box    = mp4box.Box
	reader = mp4box.Reader
)

var (
	parseBoxes = mp4box.Parse
	children   = mp4box.Children
	child      = mp4box.Child
	fullHeader = mp4box.FullHeader
	newReader  = mp4box.NewReader
	mkBox      = mp4box.Make
)

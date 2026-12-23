package transcript

import "io"

// Reading a session file from its end: a status check wants only the newest
// record of some kind, and transcripts run to gigabytes, so the file is read
// in growing windows from its end instead of from the start.
const (
	tailFirstWindow = 64 << 10
	tailMaxWindow   = 64 << 20
)

// tailScan calls scan on growing windows from the end of r (size bytes),
// quadrupling from tailFirstWindow until scan reports found, the window
// reaches the start, or it passes tailMaxWindow. cut tells scan the window
// starts mid-file, so its first line may be cut short and must be skipped.
func tailScan(r io.ReaderAt, size int64, scan func(w io.Reader, cut bool) (found bool)) {
	for window := int64(tailFirstWindow); ; window *= 4 {
		start := max(size-window, 0)
		if scan(io.NewSectionReader(r, start, size-start), start > 0) || start == 0 || window >= tailMaxWindow {
			return
		}
	}
}

// eachTailLine is eachLine for a tailScan window: when cut, the window's
// first line, which may be the end of a longer one, is skipped.
func eachTailLine(w io.Reader, cut bool, max int, fn func([]byte) bool) error {
	return eachLineAt(w, max, func(off int64, b []byte) bool {
		if cut && off == 0 {
			return true
		}
		return fn(b)
	})
}

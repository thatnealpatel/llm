package write

import (
	"io"
	"os"
)

func conjunction(w io.Writer, p []byte) {
	n, err := w.Write(p)
	if nil == err && len(p) != n { // want "redundant write count check"
		panic(io.ErrShortWrite)
	}
}

func afterReturn(w *os.File, p []byte) error {
	n, err := w.Write(p)
	if err != nil {
		return err
	}
	if n < len(p) { // want "redundant write count check"
		return io.ErrShortWrite
	}
	return nil
}

func elseIf(w io.WriteCloser, p []byte) error {
	if n, err := w.Write(p); err != nil {
		return err
	} else if n != len(p) { // want "redundant write count check"
		return io.ErrShortWrite
	}
	return nil
}

func nestedSuccess(w io.Writer, p []byte) {
	n, err := w.Write(p)
	if err == nil {
		if n != len(p) { // want "redundant write count check"
			panic(io.ErrShortWrite)
		}
	}
}

type shortWriter struct{}

func (shortWriter) Write([]byte) (int, error) { return 0, nil }

func exactSignatureWithoutContract(w shortWriter, p []byte) {
	n, err := w.Write(p)
	if err == nil && n != len(p) {
		panic(io.ErrShortWrite)
	}
}

func functionField(w struct{ Write func([]byte) (int, error) }, p []byte) {
	n, err := w.Write(p)
	if err == nil && n != len(p) {
		panic(io.ErrShortWrite)
	}
}

func differentSignature(w interface{ Write([]byte) (int, any) }, p []byte) {
	n, err := w.Write(p)
	if err == nil && n != len(p) {
		panic(io.ErrShortWrite)
	}
}

func stringWriter(w io.StringWriter, p string) {
	n, err := w.WriteString(p)
	if err == nil && n != len(p) {
		panic(io.ErrShortWrite)
	}
}

func otherCountComparisons(w io.Writer, p, other []byte) bool {
	n, err := w.Write(p)
	if err == nil && n == 0 {
		return true
	}
	n, err = w.Write(p)
	if err == nil && n != len(other) {
		return true
	}
	return false
}

func usedOnError(w io.Writer, p []byte) {
	n, err := w.Write(p)
	if err != nil && n != len(p) {
		panic(err)
	}
}

func missingDominance(w io.Writer, p []byte, stop bool) bool {
	n, err := w.Write(p)
	if err != nil {
		if stop {
			return false
		}
	}
	if n != len(p) {
		return false
	}
	return true
}

func reversedConjunction(w io.Writer, p []byte) {
	n, err := w.Write(p)
	if n != len(p) && err == nil {
		panic(io.ErrShortWrite)
	}
}

func shadowedError(w io.Writer, p []byte, other error) {
	n, err := w.Write(p)
	_ = err
	if err := other; err == nil && n != len(p) {
		panic(io.ErrShortWrite)
	}
}

func shadowedNil(w io.Writer, p []byte, nil error) {
	n, err := w.Write(p)
	if err == nil && n != len(p) {
		panic(io.ErrShortWrite)
	}
}

func shadowedLen(w io.Writer, p []byte, len func([]byte) int) {
	n, err := w.Write(p)
	if err == nil && n != len(p) {
		panic(io.ErrShortWrite)
	}
}

func reassignCount(w io.Writer, p []byte) bool {
	n, err := w.Write(p)
	if err != nil {
		return false
	}
	n++
	if n != len(p) {
		return false
	}
	return true
}

func reassignError(w io.Writer, p []byte) {
	n, err := w.Write(p)
	err = nil
	if err == nil && n != len(p) {
		panic(io.ErrShortWrite)
	}
}

func reslice(w io.Writer, p []byte) {
	n, err := w.Write(p)
	if err == nil {
		p = p[:0]
		if n != len(p) {
			panic(io.ErrShortWrite)
		}
	}
}

type onWrite func()

func (f onWrite) Write(p []byte) (int, error) {
	f()
	return len(p), nil
}

func captureData(p []byte) {
	var w io.Writer = onWrite(func() { p = p[:0] })
	n, err := w.Write(p)
	if err == nil && n != len(p) {
		panic(io.ErrShortWrite)
	}
}

func addressOfData(p []byte, wrap func(*[]byte) io.Writer) {
	w := wrap(&p)
	n, err := w.Write(p)
	if err == nil && n != len(p) {
		panic(io.ErrShortWrite)
	}
}

func sameResultSlot(w io.Writer, p []byte) {
	var result any
	result, result = w.Write(p)
	if result == nil && result != len(p) {
		panic(io.ErrShortWrite)
	}
}

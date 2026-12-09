package llm

import (
	"bytes"
	"unicode"
)

const (
	guardMaxPeriod = 128
	guardMinSpan   = 512
	guardMinReps   = 64
	guardScanEvery = 128
	guardTail      = guardMinReps*guardMaxPeriod + guardMaxPeriod
)

type loopGuard struct {
	channel string
	buf     []byte
	pushed  int
	scanned int
}

func (g *loopGuard) push(delta string) *GeneratedLoopError {
	g.buf = append(g.buf, delta...)
	if len(g.buf) > guardTail {
		g.buf = g.buf[len(g.buf)-guardTail:]
	}
	g.pushed += len(delta)
	if g.pushed-g.scanned < guardScanEvery {
		return nil
	}
	g.scanned = g.pushed
	return g.scan()
}

func (g *loopGuard) scan() *GeneratedLoopError {
	tail := g.buf
	n := len(tail)
	if n < guardMinSpan {
		return nil
	}
	for p := 1; p <= guardMaxPeriod && p < n; p++ {
		var span int
		for i := n - 1 - p; i >= 0; i-- {
			if tail[i] != tail[i+p] {
				break
			}
			span++
		}
		threshold := guardMinSpan
		if guardMinReps*p > threshold {
			threshold = guardMinReps * p
		}
		if span < threshold {
			continue
		}
		// Punctuation, numeric, and
		// whitespace-only cycles (table
		// separators, numeric columns, blank
		// runs) are legitimate output; two
		// cycles so a period splitting a
		// multi-byte rune still exposes one
		// whole rune to the decoder.
		window := tail[n-2*p : n]
		if !bytes.ContainsFunc(window, unicode.IsLetter) {
			continue
		}
		cycle := tail[n-p : n]
		return &GeneratedLoopError{
			Channel: g.channel,
			Period:  p,
			Span:    span,
			Cycle:   string(cycle),
		}
	}
	return nil
}

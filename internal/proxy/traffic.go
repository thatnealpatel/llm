package proxy

import (
	"fmt"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"
)

const (
	trafficSeconds = 60
	trafficBars    = 12
)

type inferenceCounts struct {
	Requests, Retries, Errors, Limited        int64
	Input, Output, cached, cacheReportedInput int64
}

func (c *inferenceCounts) add(d inferenceCounts) {
	c.Requests += d.Requests
	c.Retries += d.Retries
	c.Errors += d.Errors
	c.Limited += d.Limited
	c.Input += d.Input
	c.Output += d.Output
	c.cached += d.cached
	c.cacheReportedInput += d.cacheReportedInput
}

type inferenceSecond struct {
	second int64
	inferenceCounts
}

type inferenceTraffic struct {
	mu      sync.Mutex
	seconds [trafficSeconds]inferenceSecond
}

func (t *inferenceTraffic) record(now time.Time, delta inferenceCounts) {
	sec := now.Unix()
	t.mu.Lock()
	defer t.mu.Unlock()
	b := &t.seconds[sec%trafficSeconds]
	if b.second > sec {
		return
	}
	if b.second != sec {
		*b = inferenceSecond{second: sec}
	}
	b.add(delta)
}

func (obs *inferenceObs) recordResult(now time.Time, status int) {
	var c inferenceCounts
	last := obs.finalAttempt()
	if last == nil {
		return
	}
	relayFailed := obs.relayErr != nil && !obs.clientCanceled
	if status != 0 && last.Error != "canceled" && (status >= 400 || relayFailed || last.Error != "") {
		c.Errors++
	}
	if status == http.StatusTooManyRequests {
		c.Limited++
	}
	for _, u := range obs.attemptUsages {
		if u == nil {
			continue
		}
		if u.OutputTokens != nil {
			c.Output += *u.OutputTokens
		}
		if u.InputTokens != nil {
			c.Input += *u.InputTokens
			if u.CacheReadTokens != nil {
				c.cacheReportedInput += *u.InputTokens
				c.cached += *u.CacheReadTokens
			}
		}
	}
	obs.journal.traffic.record(now, c)
}

type inferencePanel struct {
	Active, Capacity int
	inferenceCounts
	RequestRate, OutputRate            float64
	InputTotal, OutputTotal, CacheRate string
	RequestBars, OutputBars            [trafficBars]int64
}

func (p *proxy) inferencePanel() inferencePanel {
	t := p.journal.traffic
	t.mu.Lock()
	now := time.Now().Unix()
	seconds := t.seconds
	t.mu.Unlock()
	panel := inferencePanel{Active: len(p.inference), Capacity: cap(p.inference)}
	for _, b := range seconds {
		age := now - b.second
		if age < 0 || age >= trafficSeconds {
			continue
		}
		panel.add(b.inferenceCounts)
		i := trafficBars - 1 - age/(trafficSeconds/trafficBars)
		panel.RequestBars[i] += b.Requests
		panel.OutputBars[i] += b.Output
	}
	for _, bars := range []*[trafficBars]int64{&panel.RequestBars, &panel.OutputBars} {
		peak := max(1, slices.Max(bars[:]))
		for i, v := range bars {
			bars[i] = int64(math.Ceil(100 * float64(v) / float64(peak)))
		}
	}
	panel.RequestRate = float64(panel.Requests) / trafficSeconds
	panel.OutputRate = float64(panel.Output) / trafficSeconds
	panel.InputTotal = tokenTotal(panel.Input)
	panel.OutputTotal = tokenTotal(panel.Output)
	panel.CacheRate = "n/a"
	if panel.cacheReportedInput > 0 {
		panel.CacheRate = fmt.Sprintf("%.0f%%", 100*float64(panel.cached)/float64(panel.cacheReportedInput))
	}
	return panel
}

func tokenTotal(n int64) string {
	v := float64(n)
	for _, suffix := range []string{"", "K", "M", "B", "T"} {
		if v < 999.5 {
			return fmt.Sprintf("%.3g%s", v, suffix)
		}
		v /= 1000
	}
	return fmt.Sprint(n)
}

// Package tokenizer provides
// unopinionated token counting functions
// for general use.
//
// The vocabulary and split pattern are from
// github.com/openai/tiktoken (MIT, Copyright (c)
// 2022 OpenAI, Shantanu Jain).
//
// The implementation for o200k
// token counting was adapted from
// github.com/tiktoken-go/tokenizer (MIT,
// Copyright (c) 2023 tiktoken-go). With
// the following modifications:
//
// - remove RE2 inexpressible `\s+(?!\S)`; instead,
// bind a whitespace run to the run
// instead of the following word and
// shift the count by at most one token
// per run; oversized pretokens split at
// [maxPieceLen] to bound the quadratic
// merge; the vocabulary parses from
// `o200k_base.tiktoken`.
//
// See github.com/thatnealpatel/yah/issues/761.
package tokenizer

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	_ "embed"
)

var (
	//go:embed o200k_base.tiktoken.gz
	o200kGz []byte // sha256:446a9538cb6c348e3516120d7c08b09f57c36495e2acfffe59a5bf8b0cfb1a2d

	o200kVocab map[string]uint
)

func init() {
	// We don't care about binary size or expanding 1
	// MiB to O(1 MiB) at runtime.
	zr, err := gzip.NewReader(bytes.NewReader(o200kGz))
	if err != nil {
		panic(fmt.Sprintf("tokenizer: corrupt embedded vocab: %v", err))
	}
	vocab := make(map[string]uint, 200000)
	scanner := bufio.NewScanner(zr)
	for scanner.Scan() {
		word, id, ok := strings.Cut(scanner.Text(), " ")
		if !ok {
			panic(fmt.Sprintf("tokenizer: corrupt embedded vocab line %q", scanner.Text()))
		}
		raw, err := base64.StdEncoding.DecodeString(word)
		if err != nil {
			panic(fmt.Sprintf("tokenizer: corrupt embedded vocab word %q: %v", word, err))
		}
		rank, err := strconv.ParseUint(id, 10, 64)
		if err != nil {
			panic(fmt.Sprintf("tokenizer: corrupt embedded vocab rank %q: %v", id, err))
		}
		vocab[string(raw)] = uint(rank)
	}
	if err := scanner.Err(); err != nil {
		panic(fmt.Sprintf("tokenizer: corrupt embedded vocab: %v", err))
	}
	o200kVocab = vocab
}

// Count estimates the o200k_base token count of text.
func Count(text string) (total int) {
	for _, piece := range splitRe.FindAllString(text, -1) {
		for len(piece) > maxPieceLen {
			total += countPiece(piece[:maxPieceLen])
			piece = piece[maxPieceLen:]
		}
		total += countPiece(piece)
	}
	return
}

// maxPieceLen bounds the O(n²) merge;
// splitting only over-counts.
const maxPieceLen = 256

var splitRe = regexp.MustCompile(
	`[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?` +
		`|[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?` +
		`|\p{N}{1,3}` +
		`| ?[^\s\p{L}\p{N}]+[\r\n/]*` +
		`|\s*[\r\n]+` +
		`|\s+`)

func countPiece(piece string) int {
	if _, ok := o200kVocab[piece]; ok {
		return 1
	}
	return len(mergePairs(piece)) - 1
}

func mergePairs(piece string) []part {
	parts := make([]part, len(piece)+1)
	for i := range parts {
		parts[i] = part{i, math.MaxUint}
	}

	getRank := func(index, skip int) uint {
		if index+skip+2 < len(parts) {
			start := parts[index].offset
			end := parts[index+skip+2].offset
			if rank, ok := o200kVocab[piece[start:end]]; ok {
				return rank
			}
		}
		return math.MaxUint
	}

	for i := 0; i < len(parts)-2; i++ {
		parts[i].rank = getRank(i, 0)
	}

	for len(parts) > 1 {
		minRank := uint(math.MaxUint)
		minIndex := 0
		for i, p := range parts[:len(parts)-1] {
			if p.rank < minRank {
				minRank = p.rank
				minIndex = i
			}
		}
		if minRank == math.MaxUint {
			break
		}

		parts[minIndex].rank = getRank(minIndex, 1)
		if minIndex > 0 {
			parts[minIndex-1].rank = getRank(minIndex-1, 1)
		}
		parts = append(parts[:minIndex+1], parts[minIndex+2:]...)
	}

	return parts
}

type part struct {
	offset int
	rank   uint
}

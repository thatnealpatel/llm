package koa

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
)

func (k *koa) clPatch(ctx context.Context, args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return errUsage
	}
	patchset := "current"
	if len(args) == 2 {
		patchset = args[1]
		n, err := strconv.ParseUint(patchset, 10, 64)
		if err != nil || n == 0 {
			return fmt.Errorf("patchset %q: want a positive decimal number", patchset)
		}
		patchset = strconv.FormatUint(n, 10)
	}
	data, err := k.gerritRequest(ctx, http.MethodGet, []string{"changes", args[0], "revisions", patchset, "patch"}, url.Values{"raw": {""}}, "text/plain", nil)
	if err != nil {
		return err
	}
	_, err = k.env.Stdout.Write(data)
	return err
}

func (k *koa) clView(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errUsage
	}
	detail, err := k.changeDetail(ctx, args[0])
	if err != nil {
		return err
	}
	if detail.CurrentRevision == "" || detail.Revisions[detail.CurrentRevision].Number <= 0 {
		return errors.New("change detail has no current patch set")
	}
	// Pin mergeability to the displayed revision even if a new patch set
	// arrives.
	mergeable, err := k.revisionMergeable(ctx, args[0], detail.CurrentRevision)
	if err != nil {
		return err
	}
	comments, err := k.changeComments(ctx, args[0])
	if err != nil {
		return err
	}
	_, err = io.WriteString(k.env.Stdout, renderChange(detail, mergeable, comments))
	return err
}

type located struct {
	path    string
	comment commentInfo
}

func flatten(comments map[string][]commentInfo) []located {
	var out []located
	for _, p := range slices.Sorted(maps.Keys(comments)) {
		for _, c := range comments[p] {
			out = append(out, located{p, c})
		}
	}
	return out
}

func accountName(a *accountInfo) string {
	if a == nil {
		return "unknown"
	}
	if v := cmp.Or(a.Username, a.Name, a.Email); v != "" {
		return v
	}
	if a.ID != nil {
		return fmt.Sprintf("account-%d", *a.ID)
	}
	return "unknown"
}

func formatLoc(path string, c commentInfo) string {
	switch {
	case c.Range != nil && c.Range.StartLine != c.Range.EndLine:
		return fmt.Sprintf("%s:%d-%d", path, c.Range.StartLine, c.Range.EndLine)
	case c.Line != 0:
		return fmt.Sprintf("%s:%d", path, c.Line)
	}
	return path
}

func renderChange(d *changeDetail, mergeable *bool, comments map[string][]commentInfo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "change %d %s %s %q\n", d.Number, d.ID, d.Status, d.Subject)
	fmt.Fprintf(&b, "revision %s ps%d\n", d.CurrentRevision, d.Revisions[d.CurrentRevision].Number)
	if mergeable == nil {
		b.WriteString("mergeable unavailable\n")
	} else {
		fmt.Fprintf(&b, "mergeable %t\n", *mergeable)
	}
	if d.UnresolvedCommentCount != nil {
		fmt.Fprintf(&b, "unresolved-threads %d\n", *d.UnresolvedCommentCount)
	}
	b.WriteString("labels\n")
	for _, name := range slices.Sorted(maps.Keys(d.Labels)) {
		l := d.Labels[name]
		fmt.Fprintf(&b, "  %s %+d", name, l.Value)
		for _, v := range l.All {
			fmt.Fprintf(&b, " %s=%+d", accountName(&v.accountInfo), v.Value)
		}
		b.WriteString("\n")
	}
	b.WriteString("messages\n")
	for _, m := range d.Messages {
		fmt.Fprintf(&b, "  %s: %s\n", accountName(m.Author), strings.ReplaceAll(m.Message, "\n", " "))
	}
	b.WriteString("comments\n")
	for _, l := range flatten(comments) {
		c := l.comment
		fmt.Fprintf(&b, "  %s ps%d %s", formatLoc(l.path, c), c.PatchSet, c.ID)
		if c.InReplyTo != "" {
			fmt.Fprintf(&b, " reply-to %s", c.InReplyTo)
		}
		if c.Side == "PARENT" {
			b.WriteString(" parent-side")
		}
		if c.Unresolved {
			b.WriteString(" unresolved")
		} else {
			b.WriteString(" resolved")
		}
		fmt.Fprintf(&b, " %s\n", accountName(c.Author))
		for line := range strings.SplitSeq(c.Message, "\n") {
			fmt.Fprintf(&b, "    %s\n", line)
		}
	}
	return b.String()
}

type loc struct {
	path       string
	start, end int
}

func parseLoc(s string) (loc, error) {
	path, lines, ok := strings.Cut(s, ":")
	if path == "" {
		return loc{}, fmt.Errorf("location %q has no path", s)
	}
	if !ok {
		return loc{path: path}, nil
	}
	first, last, isRange := strings.Cut(lines, "-")
	start, err := strconv.Atoi(first)
	if err != nil || start < 1 {
		return loc{}, fmt.Errorf("location %q: want path, path:N, or path:N-M", s)
	}
	end := start
	if isRange {
		end, err = strconv.Atoi(last)
		if err != nil || end < start {
			return loc{}, fmt.Errorf("location %q: want path, path:N, or path:N-M", s)
		}
	}
	return loc{path, start, end}, nil
}

type batchEntry struct {
	At      string `json:"at"`
	Message string `json:"message"`
}

func (k *koa) clComment(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage
	}
	change := args[0]
	fs := flag.NewFlagSet("gerrit comment", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	reply := fs.String("reply", "", "")
	resolved := fs.Bool("resolved", false, "")
	file := fs.String("F", "", "")
	positional, err := parseInterspersed(fs, args[1:])
	if err != nil {
		return err
	}

	var entries []batchEntry
	switch {
	case *file != "":
		if *reply != "" || len(positional) != 0 {
			return errors.New("-F takes no -reply, location, or message")
		}
		entries, err = readBatch(*file)
		if err != nil {
			return err
		}
	case *reply != "":
		if len(positional) != 1 {
			return errors.New("-reply takes exactly one message and no location; a reply inherits its parent's location")
		}
		return k.clReply(ctx, change, *reply, positional[0], *resolved)
	case len(positional) == 1:
		entries = []batchEntry{{
			At:      patchSetLevel,
			Message: positional[0],
		}}
	case len(positional) == 2:
		entries = []batchEntry{{
			At:      positional[0],
			Message: positional[1],
		}}
	default:
		return errUsage
	}

	detail, err := k.changeDetail(ctx, change)
	if err != nil {
		return err
	}
	revision := detail.CurrentRevision
	in, err := k.reviewFor(ctx, change, revision, entries, !*resolved)
	if err != nil {
		return err
	}
	if err := k.postReview(ctx, change, revision, in); err != nil {
		return err
	}
	_, err = fmt.Fprintf(k.env.Stdout, "posted %d comment(s) on %d ps%d\n", len(entries), detail.Number, detail.Revisions[revision].Number)
	return err
}

func (k *koa) lineRange(ctx context.Context, change, revision string, l loc) (*commentRange, error) {
	content, err := k.fileContent(ctx, change, revision, l.path)
	if err != nil {
		return nil, err
	}
	var lines []string
	if content != "" {
		lines = strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	}
	if l.end > len(lines) {
		return nil, fmt.Errorf("%s:%d-%d: line %d is past the end of the file (%d lines)", l.path, l.start, l.end, l.end, len(lines))
	}
	if l.start == l.end {
		return nil, nil
	}
	return &commentRange{
		StartLine: l.start,
		EndLine:   l.end,
		EndChar:   len(utf16.Encode([]rune(lines[l.end-1]))),
	}, nil
}

func (k *koa) reviewFor(ctx context.Context, change, revision string, entries []batchEntry, unresolved bool) (*reviewInput, error) {
	in := &reviewInput{Comments: map[string][]commentInput{}}
	var files map[string]jsontext.Value
	for _, e := range entries {
		if e.Message == "" {
			return nil, fmt.Errorf("comment at %q has an empty message", e.At)
		}
		c := commentInput{
			Message:    e.Message,
			Unresolved: unresolved,
		}
		if e.At == patchSetLevel {
			in.Comments[patchSetLevel] = append(in.Comments[patchSetLevel], c)
			continue
		}
		l, err := parseLoc(e.At)
		if err != nil {
			return nil, err
		}
		if files == nil {
			if files, err = k.revisionFiles(ctx, change, revision); err != nil {
				return nil, err
			}
		}
		if _, ok := files[l.path]; !ok {
			return nil, fmt.Errorf("%s is not in the change; files: %s", l.path, strings.Join(slices.Sorted(maps.Keys(files)), ", "))
		}
		if l.start > 0 {
			c.Line = l.end
			c.Range, err = k.lineRange(ctx, change, revision, l)
			if err != nil {
				return nil, err
			}
		}
		in.Comments[l.path] = append(in.Comments[l.path], c)
	}
	return in, nil
}

func (k *koa) clReply(ctx context.Context, change, id, message string, resolved bool) error {
	comments, err := k.changeComments(ctx, change)
	if err != nil {
		return err
	}
	for _, l := range flatten(comments) {
		if l.comment.ID != id {
			continue
		}
		in := &reviewInput{Comments: map[string][]commentInput{l.path: {{
			Message:    message,
			InReplyTo:  id,
			Unresolved: !resolved,
			Side:       l.comment.Side,
			Parent:     l.comment.Parent,
			Line:       l.comment.Line,
			Range:      l.comment.Range,
		}}}}
		if err := k.postReview(ctx, change, l.comment.CommitID, in); err != nil {
			return err
		}
		_, err = fmt.Fprintf(k.env.Stdout, "replied to %s at %s\n", id, formatLoc(l.path, l.comment))
		return err
	}
	return fmt.Errorf("no published comment with id %q (change messages are not reply targets)", id)
}

func readBatch(name string) ([]batchEntry, error) {
	r := io.Reader(os.Stdin)
	if name != "-" {
		f, err := os.Open(name)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		r = f
	}
	var entries []batchEntry
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 1<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e batchEntry
		if err := json.Unmarshal([]byte(line), &e, json.RejectUnknownMembers(true)); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", name, n, err)
		}
		if e.At == "" {
			return nil, fmt.Errorf("%s:%d: missing \"at\"", name, n)
		}
		entries = append(entries, e)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("%s: no comments", name)
	}
	return entries, nil
}

func (k *koa) searchCLs(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("gerrit search", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	limit := fs.Int("n", 25, "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 || *limit < 1 {
		return errUsage
	}
	list, err := k.queryChanges(ctx, strings.Join(fs.Args(), " "), *limit)
	if err != nil {
		return err
	}
	var b strings.Builder
	for _, c := range list {
		fmt.Fprintf(&b, "%d %-9s %s", c.Number, strings.ToLower(c.Status), c.Project)
		if c.UnresolvedCommentCount != nil {
			fmt.Fprintf(&b, " unresolved=%d", *c.UnresolvedCommentCount)
		}
		fmt.Fprintf(&b, " %s\n", c.Subject)
	}
	_, err = io.WriteString(k.env.Stdout, b.String())
	return err
}

func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for len(args) > 0 {
		arg := args[0]
		if arg == "--" {
			return append(positional, args[1:]...), nil
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			positional = append(positional, arg)
			args = args[1:]
			continue
		}

		nameValue := strings.TrimPrefix(arg, "-")
		nameValue = strings.TrimPrefix(nameValue, "-")
		name, _, hasValue := strings.Cut(nameValue, "=")
		f := fs.Lookup(name)
		n := 1
		if f != nil && !hasValue {
			boolFlag, ok := f.Value.(interface{ IsBoolFlag() bool })
			if !ok || !boolFlag.IsBoolFlag() {
				n = 2
			}
		}
		if n > len(args) {
			n = len(args)
		}
		if err := fs.Parse(args[:n]); err != nil {
			return nil, err
		}
		args = args[n:]
	}
	return positional, nil
}

func (k *koa) clAbandon(ctx context.Context, args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return errUsage
	}
	body := map[string]string{}
	if len(args) == 2 {
		if helpFlag(args[1]) {
			return flag.ErrHelp
		}
		body["message"] = args[1]
	}
	_, err := k.gerrit(ctx, http.MethodPost, []string{"changes", args[0], "abandon"}, nil, body)
	return err
}

func (k *koa) clSubmit(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errUsage
	}
	data, err := k.gerrit(ctx, http.MethodPost, []string{"changes", args[0], "submit"}, nil, struct{}{})
	if err != nil {
		return err
	}
	var change changeDetail
	if err := json.Unmarshal(data, &change); err != nil {
		return fmt.Errorf("decode submit result: %w", err)
	}
	_, err = fmt.Fprintf(k.env.Stdout, "change %d %s\n", change.Number, change.Status)
	return err
}

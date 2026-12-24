package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/codefs"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/readlimit"
)

const maxBatchReadFiles = 16

var maxBatchBlobBytes int64 = 64 << 20

type batchRangeItem struct {
	Path      string `json:"path"`
	StartLine *int   `json:"start_line"`
	EndLine   *int   `json:"end_line"`
	Outline   bool   `json:"outline"`
	Base      bool   `json:"base"`
}

type batchRangeArgs struct {
	Files []batchRangeItem `json:"files"`
}

type validatedBatchItem struct {
	raw      batchRangeItem
	rel      string
	pathNote string
}

type batchItemOutcome struct {
	prepared preparedRead
	err      error
}

func (env Env) prepareFiles(ctx context.Context, a batchRangeArgs) ([]validatedBatchItem, []batchItemOutcome, error) {
	if len(a.Files) == 0 {
		return nil, nil, fmt.Errorf("files must have at least 1 item")
	}
	if len(a.Files) > maxBatchReadFiles {
		return nil, nil, fmt.Errorf("files must have at most %d items", maxBatchReadFiles)
	}
	if env.cache == nil {
		env.cache = newFileReadCache()
	}

	items := make([]validatedBatchItem, len(a.Files))
	var uncachedBase []string
	seenBase := map[string]bool{}
	baseRev := env.baseRevision()
	for i, item := range a.Files {
		rel, pathNote, err := env.cleanPath(item.Path)
		if err != nil {
			return nil, nil, err
		}
		items[i] = validatedBatchItem{raw: item, rel: rel, pathNote: pathNote}
		if item.Base && baseRev != "" && !strings.ContainsAny(rel, "\r\n") && !seenBase[rel] {
			seenBase[rel] = true
			if _, ok := env.cache.getBase(rel); !ok {
				uncachedBase = append(uncachedBase, rel)
			}
		}
	}

	ctx = readlimit.WithLimit(ctx, readlimit.RoundLimit)
	var preloadedErrs map[string]error
	if len(uncachedBase) >= 2 {
		b := env.backend()
		_, hasCachePreloader := b.(baseCachePreloader)
		_, hasPreloader := b.(codefs.Preloader)
		if hasCachePreloader || hasPreloader {
			release, err := readlimit.Acquire(ctx)
			if err != nil {
				return nil, nil, err
			}
			func() {
				defer release()
				paths, finish := env.cache.reserveBase(uncachedBase)
				defer finish()
				if len(paths) == 0 {
					return
				}
				if bp, ok := b.(baseCachePreloader); ok {
					preloadedErrs = bp.preloadBaseInto(ctx, env.cache, paths)
				} else if p, ok := b.(codefs.Preloader); ok {
					preloadedErrs = p.PreloadBase(ctx, paths)
				}
			}()
		}
	}

	outcomes := make([]batchItemOutcome, len(items))
	var wg sync.WaitGroup
	for i, item := range items {
		release, err := readlimit.AcquireFile(ctx, len(items))
		if err != nil {
			wg.Wait()
			return nil, nil, err
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					outcomes[i] = batchItemOutcome{err: fmt.Errorf("read_files worker panic: %v", r)}
				}
			}()
			ctx, release := readlimit.Bind(ctx, release)
			defer release()
			if err := ctx.Err(); err != nil {
				outcomes[i].err = err
				return
			}
			rArgs := rangeArgs{
				Path:      item.raw.Path,
				StartLine: item.raw.StartLine,
				EndLine:   item.raw.EndLine,
				Outline:   item.raw.Outline,
			}
			if item.raw.Base {
				if preErr, ok := preloadedErrs[item.rel]; ok {
					outcomes[i] = batchItemOutcome{err: preErr}
					return
				}
				p, err := env.prepareBaseRead(ctx, item.rel, item.pathNote, rArgs)
				outcomes[i] = batchItemOutcome{prepared: p, err: err}
				return
			}
			p, err := env.prepareHeadRead(ctx, item.rel, item.pathNote, rArgs)
			outcomes[i] = batchItemOutcome{prepared: p, err: err}
		}()
	}
	wg.Wait()
	if err := env.strictErr(); err != nil {
		return nil, nil, err
	}

	for _, o := range outcomes {
		if o.err == nil {
			continue
		}
		if isPolicyError(o.err) || errors.Is(o.err, context.Canceled) || errors.Is(o.err, context.DeadlineExceeded) {
			return nil, nil, o.err
		}
	}
	return items, outcomes, nil
}

func (env Env) readFiles(ctx context.Context, raw json.RawMessage) (string, error) {
	var a batchRangeArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	items, outcomes, err := env.prepareFiles(ctx, a)
	if err != nil {
		return "", err
	}
	if outcomes[0].err != nil {
		allFailed := true
		for _, o := range outcomes {
			if o.err == nil {
				allFailed = false
				break
			}
		}
		if allFailed {
			return "", outcomes[0].err
		}
	}
	totalBudget := env.cap()
	n := len(items)
	headers := make([]string, n)
	failures := make([]string, n)
	sizes := make([]int, n)
	for i, o := range outcomes {
		headers[i] = fmt.Sprintf("=== [%d/%d] ===\n", i+1, n)
		if o.err != nil {
			label := items[i].rel
			if items[i].raw.Base {
				label = "base version of " + label
			}
			body := ""
			if items[i].pathNote != "" {
				body = items[i].pathNote + "\n"
			}
			errText := strings.NewReplacer("\r", " ", "\n", " ").Replace(o.err.Error())
			body += fmt.Sprintf("%s [error: %s]\n", label, errText)
			failures[i] = body
			sizes[i] = len(headers[i]) + len(body)
			continue
		}
		outcomes[i].prepared.batch = true
		sizes[i] = len(headers[i]) + outcomes[i].prepared.renderBudget(totalBudget)
	}
	budgets := waterFillBudgets(sizes, totalBudget)
	var out strings.Builder
	out.Grow(min(totalBudget, sumBudgets(budgets)))
	for i, o := range outcomes {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		header := headers[i]
		if budgets[i] <= len(header) {
			out.WriteString(fitBudget(header, budgets[i]))
			continue
		}
		out.WriteString(header)
		limit := budgets[i] - len(header)
		body := failures[i]
		if o.err == nil {
			o.prepared.complete = sizes[i] <= budgets[i]
			body = o.prepared.render(limit)
		}
		out.WriteString(fitBudget(body, limit))
	}
	return out.String(), nil
}

func sumBudgets(budgets []int) int {
	total := 0
	for _, n := range budgets {
		total += n
	}
	return total
}

// Count the complete section before water filling. A continuation footer is
// needed only when the allocated share cannot hold that section.
func (p preparedRead) renderBudget(limit int) int {
	size := len(notesText(p.notes))
	for _, note := range p.extra {
		size += len(note) + 1
	}
	prefix := p.prefix
	if p.outline {
		prefix += " [outline]"
	}
	total := len(p.lines)
	if total == 0 {
		return size + len(prefix) + len(" (0 lines)\n(End of file - total 0 lines)\n")
	}
	size += len(fmt.Sprintf("%s (lines %d-%d of %d)\n", prefix, p.lo, p.hi, total))
	if p.outline {
		matched := 0
		for no, line := range outlineLines(p.prefix, p.lines, p.lo, p.hi) {
			size += max(5, len(strconv.Itoa(no))) + 3 + len(line)
			matched++
			if size >= limit {
				return limit
			}
		}
		return size + len(outlineFooter(p.lo, p.hi, total, matched, p.hi, p.hi < total && p.hi-p.lo+1 >= defaultReadLines, false))
	}
	size += len(p.footer(p.hi))
	for no := p.lo; no <= p.hi && size < limit; no++ {
		if end, marker := p.foldAt(no); marker != "" {
			size += len(marker)
			no = end
			continue
		}
		text := p.lines[no-1]
		if !p.wide {
			text = clipLine(text)
		}
		size += len(text) + max(5, len(strconv.Itoa(no))) + 3
	}
	return min(size, limit)
}

func waterFillBudgets(sizes []int, budget int) []int {
	n := len(sizes)
	out := make([]int, n)
	if n == 0 || budget <= 0 {
		return out
	}
	fixed := make([]bool, n)
	remBudget := budget
	remCount := n
	for remCount > 0 {
		share := remBudget / remCount
		progressed := false
		for i, sz := range sizes {
			if !fixed[i] && sz <= share {
				fixed[i] = true
				out[i] = sz
				remBudget -= sz
				remCount--
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}
	if remCount > 0 && remBudget > 0 {
		share := remBudget / remCount
		extra := remBudget % remCount
		for i := range sizes {
			if fixed[i] {
				continue
			}
			out[i] = share
			if extra > 0 {
				out[i]++
				extra--
			}
		}
	}
	return out
}

func (env Env) preloadBaseFiles(ctx context.Context, rels []string) map[string]error {
	return preloadGitBase(ctx, env.RepoDir, env.Base, rels, false, env.cache, nil)
}

func preloadGitBase(ctx context.Context, repoDir, baseRev string, rels []string, rejectBinary bool, cache *fileReadCache, storeBlob func(string, FileBlob)) map[string]error {
	cmd, err := gitx.Command(ctx, repoDir, "cat-file", "--batch")
	if err != nil {
		return nil
	}
	if len(cmd.Env) == 0 {
		cmd.Env = append(os.Environ(), "LC_ALL=C")
	} else {
		cmd.Env = append(cmd.Env, "LC_ALL=C")
	}

	var stdinBuf strings.Builder
	specs := make([]string, len(rels))
	for i, rel := range rels {
		spec := baseRev + ":" + rel
		specs[i] = spec
		stdinBuf.WriteString(spec)
		stdinBuf.WriteByte('\n')
	}
	cmd.Stdin = strings.NewReader(stdinBuf.String())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil
	}
	done, err := perf.Start(ctx, cmd)
	if err != nil {
		return nil
	}
	finished := false
	defer func() {
		if !finished {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		done()
	}()

	br := bufio.NewReader(stdout)
	errs := map[string]error{}
	for i, rel := range rels {
		readlimit.Record(ctx, false)
		line, err := br.ReadString('\n')
		if err != nil {
			return errs
		}
		header := strings.TrimSuffix(line, "\n")
		if header == specs[i]+" missing" {
			errs[rel] = fmt.Errorf("read base %s: path %s does not exist in %s", rel, rel, baseRev)
			continue
		}
		fields := strings.Fields(header)
		if len(fields) != 3 {
			return errs
		}
		objType := fields[1]
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 {
			return errs
		}
		if objType != "blob" {
			if _, err := io.CopyN(io.Discard, br, size+1); err != nil {
				return errs
			}
			errs[rel] = fmt.Errorf("read base %s: path is a %s, not a file", rel, objType)
			continue
		}
		if size > maxBatchBlobBytes {
			errs[rel] = fmt.Errorf("read base %s: file size %d exceeds %d-byte limit", rel, size, maxBatchBlobBytes)
			if size > maxBatchBlobBytes*2 {
				return errs
			}
			if _, err := io.CopyN(io.Discard, br, size+1); err != nil {
				return errs
			}
			continue
		}
		buf := make([]byte, size)
		if _, err := io.ReadFull(br, buf); err != nil {
			return errs
		}
		if delim, err := br.ReadByte(); err != nil || delim != '\n' {
			return errs
		}
		if rejectBinary && (bytes.IndexByte(buf, 0) >= 0 || !utf8.Valid(buf)) {
			errs[rel] = fmt.Errorf("read base %s: binary file (%d bytes)", rel, size)
			if storeBlob != nil {
				storeBlob(rel, FileBlob{Size: size, Binary: true})
			}
			continue
		}
		content := string(buf)
		if cache != nil {
			cache.putBase(rel, content)
		}
		if storeBlob != nil {
			storeBlob(rel, FileBlob{Content: content, Size: size})
		}
	}

	finished = true
	_ = cmd.Wait()
	return errs
}

func fitBudget(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(s) <= limit {
		return s
	}
	const suffix = "\n[output truncated]\n"
	if limit <= len(suffix) {
		return suffix[:limit]
	}
	room := limit - len(suffix)
	end := trimIncompleteUTF8(s, room)
	return s[:end] + suffix
}

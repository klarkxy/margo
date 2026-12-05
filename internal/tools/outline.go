package tools

import (
	"fmt"
	"strings"
)

var outlinePrefixes = []string{
	"func ",
	"type ",
	"package ",
	"def ",
	"async def ",
	"class ",
	"struct ",
	"enum ",
	"interface ",
	"trait ",
	"impl ",
	"impl<",
	"mod ",
	"fn ",
	"pub fn ",
	"pub async fn ",
	"pub struct ",
	"pub enum ",
	"pub trait ",
	"pub mod ",
	"pub type ",
	"export function ",
	"export async function ",
	"export default function ",
	"export class ",
	"export default class ",
	"export interface ",
	"export type ",
	"export enum ",
	"export const ",
	"function ",
	"async function ",
	"namespace ",
	"protocol ",
	"extension ",
	"fun ",
	"suspend fun ",
	"CREATE TABLE ",
	"CREATE INDEX ",
	"CREATE VIEW ",
	"CREATE FUNCTION ",
}

func isOutlineLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "/*") || strings.HasPrefix(trimmed, "*") {
		return false
	}
	indent := len(line) - len(strings.TrimLeft(line, " \t"))
	if indent == 0 && strings.HasPrefix(trimmed, "#") {
		hashes := 0
		for hashes < len(trimmed) && trimmed[hashes] == '#' {
			hashes++
		}
		if hashes >= 1 && hashes <= 4 && hashes < len(trimmed) && trimmed[hashes] == ' ' {
			return true
		}
	}
	if indent == 0 && strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") && len(trimmed) > 2 {
		return true
	}
	if indent > 4 {
		return false
	}
	for _, p := range outlinePrefixes {
		if strings.HasPrefix(trimmed, p) {
			return true
		}
	}
	return false
}

// renderOutline renders a compact line-numbered skeleton of top-level
// declarations and headings in [lo..hi] without external AST dependencies.
func renderOutline(prefix string, lines []string, lo, hi, limit int, notes, extra []string) string {
	total := len(lines)
	var out strings.Builder
	out.WriteString(notesText(notes))
	if total == 0 {
		out.WriteString(prefix + " [outline] (0 lines)\n")
		for _, n := range extra {
			out.WriteString(n + "\n")
		}
		out.WriteString("(End of file - total 0 lines)\n")
		return out.String()
	}
	out.WriteString(fmt.Sprintf("%s [outline] (lines %d-%d of %d)\n", prefix, lo, hi, total))
	for _, n := range extra {
		out.WriteString(n + "\n")
	}
	used := out.Len()
	matched := 0
	truncated := false
	lastShown := lo - 1
	for no := lo; no <= hi; no++ {
		if !isOutlineLine(lines[no-1]) {
			continue
		}
		entry := fmt.Sprintf("%5d  %s\n", no, clipLine(lines[no-1]))
		if matched > 0 && used+len(entry)+readFooterReserve > limit {
			truncated = true
			break
		}
		out.WriteString(entry)
		used += len(entry)
		matched++
		lastShown = no
	}
	switch {
	case truncated:
		out.WriteString(fmt.Sprintf("Output capped. Outline shown through line %d of %d. Use start_line=%d to continue.\n", lastShown, total, lastShown+1))
	case matched == 0:
		out.WriteString(fmt.Sprintf("(No outline declarations found in lines %d-%d of %d)\n", lo, hi, total))
	default:
		out.WriteString(fmt.Sprintf("(Outline: %d entries in lines %d-%d of %d)\n", matched, lo, hi, total))
	}
	return out.String()
}

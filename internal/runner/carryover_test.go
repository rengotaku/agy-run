package runner

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rengotaku/agy-run/internal/config"
)

const carryoverStub = `#!/bin/sh
if [ "$1" = "models" ]; then
  exit 0
fi
logfile=""
model=""
prompt=""
prev=""
for a in "$@"; do
  case "$prev" in
    --log-file) logfile="$a" ;;
    --model) model="$a" ;;
    -p) prompt="$a" ;;
  esac
  prev="$a"
done
n=0
if [ -n "$STUB_COUNT_FILE" ]; then
  if [ -f "$STUB_COUNT_FILE" ]; then n=$(cat "$STUB_COUNT_FILE"); else n=0; fi
  n=$((n + 1))
  echo "$n" > "$STUB_COUNT_FILE"
fi
if [ -n "$STUB_CALL_DIR" ]; then
  mkdir -p "$STUB_CALL_DIR"
  printf '%s\n' "$@" > "$STUB_CALL_DIR/call-$n.args"
  printf '%s' "$prompt" > "$STUB_CALL_DIR/call-$n.prompt"
fi
rl=0
if [ -n "$STUB_RL_MODEL" ] && [ "$model" = "$STUB_RL_MODEL" ]; then rl=1; fi
if [ -n "$logfile" ]; then
  printf 'conversation=%s\n' "${STUB_CONV}" > "$logfile"
  if [ -n "$STUB_LOG_EXTRA" ]; then printf '%s\n' "$STUB_LOG_EXTRA" >> "$logfile"; fi
  if [ "$rl" = "1" ]; then
    printf 'HTTP 429 resource_exhausted. Resets in %s\n' "${STUB_RESET:-0h0m1s}" >> "$logfile"
  fi
fi
if [ "$rl" = "1" ]; then exit 0; fi
if [ -n "$STUB_BODY" ]; then printf '%s\n' "$STUB_BODY"; fi
exit ${STUB_EXIT:-0}
`

func freezeNow(t *testing.T, now time.Time) {
	t.Helper()
	orig := timeNow
	timeNow = func() time.Time { return now }
	t.Cleanup(func() { timeNow = orig })
}

func useCarryoverStub(t *testing.T, home string) string {
	t.Helper()
	bin := filepath.Join(home, ".local", "bin", "agy")
	if err := os.WriteFile(bin, []byte(carryoverStub), 0o755); err != nil {
		t.Fatal(err)
	}
	callDir := filepath.Join(t.TempDir(), "calls")
	countFile := filepath.Join(t.TempDir(), "count")
	t.Setenv("STUB_CALL_DIR", callDir)
	t.Setenv("STUB_COUNT_FILE", countFile)
	return callDir
}

func carryoverTranscriptPath(home, convID string) string {
	return filepath.Join(home, ".gemini", "antigravity-cli", "brain", convID,
		".system_generated", "logs", "transcript_full.jsonl")
}

func carryoverHandoffPath(home, convID string, now time.Time) string {
	return filepath.Join(home, ".gemini", "antigravity-cli", "handoff",
		convID+"-"+now.Format("20060102_150405")+".md")
}

func writeCarryoverTranscript(t *testing.T, home, convID string, lines []string, mtime time.Time) string {
	t.Helper()
	path := carryoverTranscriptPath(home, convID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func carryoverUserLine(content string, at time.Time) string {
	b, _ := json.Marshal(map[string]any{
		"type":       "USER_INPUT",
		"content":    "<USER_REQUEST>" + content + "</USER_REQUEST>",
		"created_at": at.UTC().Format(time.RFC3339),
	})
	return string(b)
}

func carryoverModelLine(content string, input, cache, output int64, at time.Time, reads ...string) string {
	m := map[string]any{
		"type":              "PLANNER_RESPONSE",
		"content":           content,
		"created_at":        at.UTC().Format(time.RFC3339),
		"input_tokens":      input,
		"cache_read_tokens": cache,
		"output_tokens":     output,
	}
	if len(reads) > 0 {
		var calls []map[string]any
		for _, p := range reads {
			calls = append(calls, map[string]any{
				"name": "read_file",
				"args": map[string]any{"Path": p},
			})
		}
		m["tool_calls"] = calls
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func parseResultMap(t *testing.T, out string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("stdout is not a single JSON object: %v\n---\n%s", err, out)
	}
	return m
}

func callArgs(t *testing.T, callDir string, n int) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(callDir, fmt.Sprintf("call-%d.args", n)))
	if err != nil {
		t.Fatalf("read call %d args: %v", n, err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	for i, ln := range lines {
		if ln == "-p" {
			return lines[:i]
		}
	}
	return lines
}

func callPrompt(t *testing.T, callDir string, n int) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(callDir, fmt.Sprintf("call-%d.prompt", n)))
	if err != nil {
		t.Fatalf("read call %d prompt: %v", n, err)
	}
	return string(data)
}

func hasConversationArg(args []string, want string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--conversation" && args[i+1] == want {
			return true
		}
	}
	return false
}

func hasArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func handoffFiles(t *testing.T, home string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(home, ".gemini", "antigravity-cli", "handoff", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

func TestCarryoverStartsNewConversation(t *testing.T) {
	home := newHome(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freezeNow(t, now)
	callDir := useCarryoverStub(t, home)
	const oldConv = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const newConv = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	t.Setenv("STUB_CONV", newConv)
	t.Setenv("STUB_BODY", "new answer")

	calmAt := now.Add(-10 * time.Minute)
	writeCarryoverTranscript(t, home, oldConv, []string{
		carryoverUserLine("前の依頼", now.Add(-15*time.Minute)),
		carryoverModelLine("前の回答", 150000, 50000, 0, calmAt),
	}, calmAt)

	rc, out, errb := run(t, home, []string{"-C", oldConv, "今回の依頼"})
	if rc != config.ExitOK {
		t.Fatalf("rc = %d, want 0\nstderr: %s", rc, errb)
	}
	args := callArgs(t, callDir, 1)
	if hasArg(args, "--conversation") {
		t.Errorf("--conversation must not be passed when switching: %v", args)
	}
	wantHandoff := carryoverHandoffPath(home, oldConv, now)
	prompt := callPrompt(t, callDir, 1)
	if !strings.Contains(prompt, wantHandoff) {
		t.Errorf("prompt missing handoff path %q: %q", wantHandoff, prompt)
	}
	if !strings.Contains(prompt, "今回の依頼") {
		t.Errorf("prompt missing current request: %q", prompt)
	}
	r := parseResult(t, out)
	if r.ConversationID != newConv {
		t.Errorf("conversation_id = %q, want new %q", r.ConversationID, newConv)
	}
	raw := parseResultMap(t, out)
	if raw["previous_conversation_id"] != oldConv {
		t.Errorf("previous_conversation_id = %v, want %q", raw["previous_conversation_id"], oldConv)
	}
	if raw["handoff_file"] != wantHandoff {
		t.Errorf("handoff_file = %v, want %q", raw["handoff_file"], wantHandoff)
	}
	if _, err := os.Stat(wantHandoff); err != nil {
		t.Errorf("handoff file not written: %v", err)
	}
	warns := strings.Join(r.Warnings, "\n")
	if !strings.Contains(warns, "200000") || !strings.Contains(warns, "600") {
		t.Errorf("warnings should mention context size (200000) and idle time (600s): %v", r.Warnings)
	}
}

func TestCarryoverKeepsRecentConversation(t *testing.T) {
	home := newHome(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freezeNow(t, now)
	callDir := useCarryoverStub(t, home)
	const oldConv = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	t.Setenv("STUB_CONV", oldConv)

	at := now.Add(-(4*time.Minute + 59*time.Second))
	writeCarryoverTranscript(t, home, oldConv, []string{
		carryoverUserLine("前の依頼", now.Add(-10*time.Minute)),
		carryoverModelLine("前の回答", 150000, 50000, 0, at),
	}, at)

	rc, out, errb := run(t, home, []string{"-C", oldConv, "続き"})
	if rc != config.ExitOK {
		t.Fatalf("rc = %d, want 0\nstderr: %s", rc, errb)
	}
	args := callArgs(t, callDir, 1)
	if !hasConversationArg(args, oldConv) {
		t.Errorf("expected --conversation %s, got %v", oldConv, args)
	}
	raw := parseResultMap(t, out)
	if _, ok := raw["previous_conversation_id"]; ok {
		t.Errorf("previous_conversation_id should be omitted: %v", raw["previous_conversation_id"])
	}
	if _, ok := raw["handoff_file"]; ok {
		t.Errorf("handoff_file should be omitted: %v", raw["handoff_file"])
	}
	if files := handoffFiles(t, home); len(files) != 0 {
		t.Errorf("handoff files should not be created: %v", files)
	}
}

func TestCarryoverKeepsSmallConversation(t *testing.T) {
	home := newHome(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freezeNow(t, now)
	callDir := useCarryoverStub(t, home)
	const oldConv = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	t.Setenv("STUB_CONV", oldConv)

	at := now.Add(-10 * time.Minute)
	writeCarryoverTranscript(t, home, oldConv, []string{
		carryoverUserLine("前の依頼", now.Add(-15*time.Minute)),
		carryoverModelLine("前の回答", 90000, 10000, 0, at),
	}, at)

	rc, _, errb := run(t, home, []string{"-C", oldConv, "続き"})
	if rc != config.ExitOK {
		t.Fatalf("rc = %d, want 0\nstderr: %s", rc, errb)
	}
	args := callArgs(t, callDir, 1)
	if !hasConversationArg(args, oldConv) {
		t.Errorf("expected --conversation %s at exactly 100000 tokens, got %v", oldConv, args)
	}
}

func TestCarryoverCountsCachedTokens(t *testing.T) {
	home := newHome(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freezeNow(t, now)
	callDir := useCarryoverStub(t, home)
	const oldConv = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const newConv = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	t.Setenv("STUB_CONV", newConv)

	at := now.Add(-10 * time.Minute)
	writeCarryoverTranscript(t, home, oldConv, []string{
		carryoverUserLine("前の依頼", now.Add(-15*time.Minute)),
		carryoverModelLine("前の回答", 10000, 190000, 0, at),
	}, at)

	rc, out, errb := run(t, home, []string{"-C", oldConv, "続き"})
	if rc != config.ExitOK {
		t.Fatalf("rc = %d, want 0\nstderr: %s", rc, errb)
	}
	args := callArgs(t, callDir, 1)
	if hasArg(args, "--conversation") {
		t.Errorf("cached tokens should count toward context and switch: %v", args)
	}
	raw := parseResultMap(t, out)
	if raw["previous_conversation_id"] != oldConv {
		t.Errorf("previous_conversation_id = %v, want %q", raw["previous_conversation_id"], oldConv)
	}
}

func TestCarryoverUsesMtimeWhenLastEntryIsModelCall(t *testing.T) {
	home := newHome(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freezeNow(t, now)
	callDir := useCarryoverStub(t, home)
	const oldConv = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	t.Setenv("STUB_CONV", oldConv)

	writeCarryoverTranscript(t, home, oldConv, []string{
		carryoverUserLine("前の依頼", now.Add(-15*time.Minute)),
		carryoverModelLine("前の回答", 150000, 50000, 0, now.Add(-8*time.Minute)),
	}, now.Add(-time.Minute))

	rc, _, errb := run(t, home, []string{"-C", oldConv, "続き"})
	if rc != config.ExitOK {
		t.Fatalf("rc = %d, want 0\nstderr: %s", rc, errb)
	}
	args := callArgs(t, callDir, 1)
	if !hasConversationArg(args, oldConv) {
		t.Errorf("last model call line should use file mtime (1 min ago), so keep conversation: %v", args)
	}
}

func TestCarryoverIgnoresMtimeAfterRateLimitedRequest(t *testing.T) {
	home := newHome(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freezeNow(t, now)
	callDir := useCarryoverStub(t, home)
	const oldConv = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const newConv = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	t.Setenv("STUB_CONV", newConv)

	writeCarryoverTranscript(t, home, oldConv, []string{
		carryoverUserLine("前の依頼", now.Add(-3*time.Hour-time.Minute)),
		carryoverModelLine("前の回答", 150000, 50000, 0, now.Add(-3*time.Hour)),
		carryoverUserLine("枠切れのあとに足された依頼", now.Add(-time.Minute)),
	}, now.Add(-time.Minute))

	rc, out, errb := run(t, home, []string{"-C", oldConv, "続き"})
	if rc != config.ExitOK {
		t.Fatalf("rc = %d, want 0\nstderr: %s", rc, errb)
	}
	args := callArgs(t, callDir, 1)
	if hasArg(args, "--conversation") {
		t.Errorf("must use last model call created_at (3h ago), not mtime: %v", args)
	}
	raw := parseResultMap(t, out)
	if raw["previous_conversation_id"] != oldConv {
		t.Errorf("previous_conversation_id = %v, want %q", raw["previous_conversation_id"], oldConv)
	}
}

func TestCarryoverHandoffContents(t *testing.T) {
	home := newHome(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freezeNow(t, now)
	useCarryoverStub(t, home)
	const oldConv = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const newConv = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	t.Setenv("STUB_CONV", newConv)

	tp := writeCarryoverTranscript(t, home, oldConv, []string{
		carryoverUserLine("最初の依頼", now.Add(-12*time.Minute)),
		carryoverModelLine("回答1の全文", 200000, 0, 0, now.Add(-11*time.Minute), "/a.txt", "/b.txt"),
		carryoverUserLine("二番目の依頼", now.Add(-10*time.Minute)),
		carryoverModelLine("最後の空でない回答\n二行目の本文", 200000, 0, 0, now.Add(-9*time.Minute), "/a.txt", "/c.txt"),
		carryoverUserLine("最後の依頼", now.Add(-8*time.Minute)),
	}, now.Add(-8*time.Minute))

	rc, out, errb := run(t, home, []string{"-C", oldConv, "次の依頼"})
	if rc != config.ExitOK {
		t.Fatalf("rc = %d, want 0\nstderr: %s", rc, errb)
	}
	raw := parseResultMap(t, out)
	handoff, _ := raw["handoff_file"].(string)
	if handoff == "" {
		t.Fatalf("handoff_file missing: %v", raw)
	}
	data, err := os.ReadFile(handoff)
	if err != nil {
		t.Fatalf("read handoff: %v", err)
	}
	text := string(data)
	for _, want := range []string{oldConv, tp, "最初の依頼", "二番目の依頼", "最後の依頼", "最後の空でない回答\n二行目の本文", "最後の依頼は回答の前に止まっている"} {
		if !strings.Contains(text, want) {
			t.Errorf("handoff missing %q\n---\n%s", want, text)
		}
	}
	if strings.Contains(text, "<USER_REQUEST>") || strings.Contains(text, "</USER_REQUEST>") {
		t.Errorf("handoff should contain only inside <USER_REQUEST>: %s", text)
	}
	i1 := strings.Index(text, "最初の依頼")
	i2 := strings.Index(text, "二番目の依頼")
	i3 := strings.Index(text, "最後の依頼")
	if i1 < 0 || i1 >= i2 || i2 >= i3 {
		t.Errorf("requests not in oldest order: %d %d %d", i1, i2, i3)
	}
	ia := strings.Index(text, "/a.txt")
	ib := strings.Index(text, "/b.txt")
	ic := strings.Index(text, "/c.txt")
	if ia < 0 || ia >= ib || ib >= ic {
		t.Errorf("read paths not in first-read order/deduped: %d %d %d\n%s", ia, ib, ic, text)
	}
	if strings.Count(text, "/a.txt") != 1 {
		t.Errorf("/a.txt should appear once (deduped): %d\n%s", strings.Count(text, "/a.txt"), text)
	}
	info, err := os.Stat(handoff)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("handoff file mode = %o, want 600", info.Mode().Perm())
	}
	dirInfo, err := os.Stat(filepath.Dir(handoff))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("handoff dir mode = %o, want 700", dirInfo.Mode().Perm())
	}
}

func TestCarryoverHandoffRequestHeadings(t *testing.T) {
	home := newHome(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freezeNow(t, now)
	useCarryoverStub(t, home)
	const oldConv = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const newConv = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	t.Setenv("STUB_CONV", newConv)

	requests := []string{
		"最初の依頼です\n\n空行のあとの行",
		"二番目の依頼です",
		"三番目の依頼です\n\nこれも空行のあと",
		"最後の依頼です",
	}
	lines := []string{
		carryoverUserLine(requests[0], now.Add(-20*time.Minute)),
		carryoverModelLine("回答1", 200000, 0, 0, now.Add(-19*time.Minute)),
		carryoverUserLine(requests[1], now.Add(-18*time.Minute)),
		carryoverModelLine("回答2", 200000, 0, 0, now.Add(-17*time.Minute)),
		carryoverUserLine(requests[2], now.Add(-16*time.Minute)),
		carryoverModelLine("回答3", 200000, 0, 0, now.Add(-15*time.Minute)),
		carryoverUserLine(requests[3], now.Add(-14*time.Minute)),
	}
	writeCarryoverTranscript(t, home, oldConv, lines, now.Add(-14*time.Minute))

	rc, out, errb := run(t, home, []string{"-C", oldConv, "次の依頼"})
	if rc != config.ExitOK {
		t.Fatalf("rc = %d, want 0\nstderr: %s", rc, errb)
	}
	raw := parseResultMap(t, out)
	handoff, _ := raw["handoff_file"].(string)
	data, err := os.ReadFile(handoff)
	if err != nil {
		t.Fatalf("read handoff: %v", err)
	}
	text := string(data)
	prev := -1
	for i, req := range requests {
		heading := fmt.Sprintf("### 依頼 %d", i+1)
		at := strings.Index(text, heading)
		if at < 0 {
			t.Fatalf("handoff missing heading %q\n---\n%s", heading, text)
		}
		if at <= prev {
			t.Errorf("heading %q is not in order (index=%d prev=%d)\n---\n%s", heading, at, prev, text)
		}
		prev = at
		reqAt := strings.Index(text[at:], req)
		if reqAt < 0 {
			t.Errorf("request %d is not under heading %q\n---\n%s", i+1, heading, text)
		}
		if i+1 < len(requests) {
			nextHeading := fmt.Sprintf("### 依頼 %d", i+2)
			if nextAt := strings.Index(text[at:], nextHeading); nextAt >= 0 && reqAt > nextAt {
				t.Errorf("request %d appears after next heading %q\n---\n%s", i+1, nextHeading, text)
			}
		}
	}
	if !strings.Contains(text, "最後の依頼は回答の前に止まっている") {
		t.Errorf("handoff missing unanswered-last-request sentence\n---\n%s", text)
	}
}

func TestCarryoverKeepFlag(t *testing.T) {
	home := newHome(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freezeNow(t, now)
	callDir := useCarryoverStub(t, home)
	const oldConv = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	t.Setenv("STUB_CONV", oldConv)

	at := now.Add(-10 * time.Minute)
	writeCarryoverTranscript(t, home, oldConv, []string{
		carryoverUserLine("前の依頼", now.Add(-15*time.Minute)),
		carryoverModelLine("前の回答", 200000, 0, 0, at),
	}, at)

	rc, out, errb := run(t, home, []string{"-C", oldConv, "--keep-conversation", "続き"})
	if rc != config.ExitOK {
		t.Fatalf("rc = %d, want 0\nstderr: %s", rc, errb)
	}
	args := callArgs(t, callDir, 1)
	if !hasConversationArg(args, oldConv) {
		t.Errorf("--keep-conversation must keep --conversation %s: %v", oldConv, args)
	}
	if prompt := callPrompt(t, callDir, 1); prompt != "続き" {
		t.Errorf("prompt = %q, want plain request", prompt)
	}
	raw := parseResultMap(t, out)
	if _, ok := raw["previous_conversation_id"]; ok {
		t.Errorf("previous_conversation_id should be omitted: %v", raw["previous_conversation_id"])
	}
	if _, ok := raw["handoff_file"]; ok {
		t.Errorf("handoff_file should be omitted: %v", raw["handoff_file"])
	}
	if files := handoffFiles(t, home); len(files) != 0 {
		t.Errorf("handoff files should not be created: %v", files)
	}
}

func TestCarryoverMissingTranscriptContinues(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	const oldConv = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	cases := []struct {
		name  string
		write func(t *testing.T, home string)
	}{
		{
			name: "missing",
			write: func(t *testing.T, home string) {
			},
		},
		{
			name: "malformed",
			write: func(t *testing.T, home string) {
				writeCarryoverTranscript(t, home, oldConv, []string{"{broken json"}, now.Add(-10*time.Minute))
			},
		},
		{
			name: "no input_tokens line",
			write: func(t *testing.T, home string) {
				writeCarryoverTranscript(t, home, oldConv, []string{
					carryoverUserLine("前の依頼", now.Add(-15*time.Minute)),
				}, now.Add(-10*time.Minute))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := newHome(t)
			freezeNow(t, now)
			callDir := useCarryoverStub(t, home)
			t.Setenv("STUB_CONV", oldConv)
			tc.write(t, home)

			rc, out, errb := run(t, home, []string{"-C", oldConv, "続き"})
			if rc != config.ExitOK {
				t.Fatalf("rc = %d, want 0\nstderr: %s", rc, errb)
			}
			args := callArgs(t, callDir, 1)
			if !hasConversationArg(args, oldConv) {
				t.Errorf("missing/unreadable transcript should continue conversation: %v", args)
			}
			r := parseResult(t, out)
			if len(r.Warnings) == 0 {
				t.Errorf("expected a warning for missing/unreadable transcript")
			}
			raw := parseResultMap(t, out)
			if _, ok := raw["previous_conversation_id"]; ok {
				t.Errorf("previous_conversation_id should be omitted: %v", raw["previous_conversation_id"])
			}
		})
	}
}

func TestCarryoverHandoffWriteFailureStops(t *testing.T) {
	home := newHome(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freezeNow(t, now)
	callDir := useCarryoverStub(t, home)
	const oldConv = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	t.Setenv("STUB_CONV", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb")

	at := now.Add(-10 * time.Minute)
	writeCarryoverTranscript(t, home, oldConv, []string{
		carryoverUserLine("前の依頼", now.Add(-15*time.Minute)),
		carryoverModelLine("前の回答", 200000, 0, 0, at),
	}, at)
	// Make the handoff directory path a regular file so creating/writing fails.
	handoffDir := filepath.Join(home, ".gemini", "antigravity-cli", "handoff")
	if err := os.MkdirAll(filepath.Dir(handoffDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(handoffDir, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}

	rc, out, errb := run(t, home, []string{"-C", oldConv, "続き"})
	if rc != config.ExitUsage {
		t.Fatalf("rc = %d, want 2\nstderr: %s", rc, errb)
	}
	raw := parseResultMap(t, out)
	if raw["exit_code"] != float64(config.ExitUsage) {
		t.Errorf("exit_code = %v, want 2", raw["exit_code"])
	}
	errObj, _ := raw["error"].(map[string]any)
	if errObj == nil || errObj["reason"] != "handoff_write_error" {
		t.Errorf("error = %v, want handoff_write_error", raw["error"])
	}
	if _, err := os.Stat(filepath.Join(callDir, "call-1.args")); !os.IsNotExist(err) {
		t.Errorf("agy must not be spawned when handoff write fails (stat err=%v)", err)
	}
}

func TestCarryoverModelFallbackReusesHandoff(t *testing.T) {
	home := newHome(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freezeNow(t, now)
	callDir := useCarryoverStub(t, home)
	const oldConv = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const newConv = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	t.Setenv("STUB_CONV", newConv)
	t.Setenv("STUB_RL_MODEL", "gemini-3.5-flash-high")
	t.Setenv("STUB_BODY", "ok on fallback")

	at := now.Add(-10 * time.Minute)
	writeCarryoverTranscript(t, home, oldConv, []string{
		carryoverUserLine("前の依頼", now.Add(-15*time.Minute)),
		carryoverModelLine("前の回答", 200000, 0, 0, at),
	}, at)

	rc, out, errb := run(t, home, []string{"-C", oldConv, "-m", "gemini-3.5-flash-high,gemini-3.1-pro-high", "今回の依頼"})
	if rc != config.ExitOK {
		t.Fatalf("rc = %d, want 0\nstderr: %s", rc, errb)
	}
	args1 := callArgs(t, callDir, 1)
	args2 := callArgs(t, callDir, 2)
	if hasArg(args1, "--conversation") || hasArg(args2, "--conversation") {
		t.Errorf("both attempts must omit --conversation: call1=%v call2=%v", args1, args2)
	}
	wantHandoff := carryoverHandoffPath(home, oldConv, now)
	p1 := callPrompt(t, callDir, 1)
	p2 := callPrompt(t, callDir, 2)
	if !strings.Contains(p1, wantHandoff) || !strings.Contains(p2, wantHandoff) {
		t.Errorf("both attempts must use the same handoff %q:\ncall1=%q\ncall2=%q", wantHandoff, p1, p2)
	}
	if !strings.Contains(p2, "今回の依頼") {
		t.Errorf("second prompt missing current request: %q", p2)
	}
	if files := handoffFiles(t, home); len(files) != 1 {
		t.Errorf("handoff files = %v, want exactly 1 reused file", files)
	}
	raw := parseResultMap(t, out)
	if raw["previous_conversation_id"] != oldConv || raw["handoff_file"] != wantHandoff {
		t.Errorf("result mismatch: prev=%v handoff=%v", raw["previous_conversation_id"], raw["handoff_file"])
	}
	if raw["conversation_id"] != newConv {
		t.Errorf("conversation_id = %v, want %q", raw["conversation_id"], newConv)
	}
}

func TestCarryoverIndexRecord(t *testing.T) {
	home := newHome(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freezeNow(t, now)
	useCarryoverStub(t, home)
	const oldConv = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const newConv = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	t.Setenv("STUB_CONV", newConv)
	t.Setenv("STUB_BODY", "ok")

	at := now.Add(-10 * time.Minute)
	writeCarryoverTranscript(t, home, oldConv, []string{
		carryoverUserLine("前の依頼", now.Add(-15*time.Minute)),
		carryoverModelLine("前の回答", 200000, 0, 0, at),
	}, at)

	rc, _, errb := run(t, home, []string{"-C", oldConv, "元の依頼"})
	if rc != config.ExitOK {
		t.Fatalf("rc = %d, want 0\nstderr: %s", rc, errb)
	}
	idx := filepath.Join(home, "data", "agy-run", "index.jsonl")
	data, err := os.ReadFile(idx)
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(data))), &rec); err != nil {
		t.Fatalf("unmarshal index: %v\n%s", err, data)
	}
	if rec["previous_conversation_id"] != oldConv {
		t.Errorf("previous_conversation_id = %v, want %q", rec["previous_conversation_id"], oldConv)
	}
	if rec["prompt"] != "元の依頼" {
		t.Errorf("prompt = %v, want original request", rec["prompt"])
	}
	if rec["continued"] != true {
		t.Errorf("continued = %v, want true", rec["continued"])
	}
	if rec["conversation_id"] != newConv {
		t.Errorf("conversation_id = %v, want %q", rec["conversation_id"], newConv)
	}
}

func TestCarryoverMinTokensZeroDisables(t *testing.T) {
	home := newHome(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freezeNow(t, now)
	callDir := useCarryoverStub(t, home)
	const oldConv = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	t.Setenv("STUB_CONV", oldConv)
	t.Setenv("AGY_RUN_CARRYOVER_MIN_TOKENS", "0")

	at := now.Add(-10 * time.Minute)
	writeCarryoverTranscript(t, home, oldConv, []string{
		carryoverUserLine("前の依頼", now.Add(-15*time.Minute)),
		carryoverModelLine("前の回答", 200000, 0, 0, at),
	}, at)

	rc, out, errb := run(t, home, []string{"-C", oldConv, "続き"})
	if rc != config.ExitOK {
		t.Fatalf("rc = %d, want 0\nstderr: %s", rc, errb)
	}
	args := callArgs(t, callDir, 1)
	if !hasConversationArg(args, oldConv) {
		t.Errorf("AGY_RUN_CARRYOVER_MIN_TOKENS=0 must disable carryover: %v", args)
	}
	raw := parseResultMap(t, out)
	if _, ok := raw["handoff_file"]; ok {
		t.Errorf("handoff_file should be omitted: %v", raw["handoff_file"])
	}
}

func TestCarryoverHandoffReadableInSandbox(t *testing.T) {
	home, _, _ := setupRealSandboxEnv(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freezeNow(t, now)
	const oldConv = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const newConv = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	at := now.Add(-10 * time.Minute)
	writeCarryoverTranscript(t, home, oldConv, []string{
		carryoverUserLine("隔離から読む依頼", now.Add(-15*time.Minute)),
		carryoverModelLine("前の回答", 200000, 0, 0, at),
	}, at)
	wantHandoff := carryoverHandoffPath(home, oldConv, now)
	script := fmt.Sprintf(`#!/bin/sh
logfile=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--log-file" ]; then logfile="$a"; fi
  prev="$a"
done
if [ -n "$logfile" ]; then printf 'conversation=%%s\n' %q > "$logfile"; fi
cat '%s'
`, newConv, wantHandoff)
	writeAgyScript(t, home, script)

	rc, out, errb := runSandbox(t, home, []string{"-C", oldConv, "今回の依頼"}, nil)
	if rc != config.ExitOK {
		t.Fatalf("rc = %d, want 0\nstdout: %s\nstderr: %s", rc, out, errb)
	}
	r := parseResult(t, out)
	if !strings.Contains(r.Body, "隔離から読む依頼") {
		t.Errorf("sandbox could not read handoff %s; body=%q", wantHandoff, r.Body)
	}
}

func TestCarryoverContinueAndConvIDDropsBothFlags(t *testing.T) {
	home := newHome(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freezeNow(t, now)
	callDir := useCarryoverStub(t, home)
	const oldConv = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const newConv = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	t.Setenv("STUB_CONV", newConv)
	t.Setenv("STUB_BODY", "new answer")

	at := now.Add(-10 * time.Minute)
	writeCarryoverTranscript(t, home, oldConv, []string{
		carryoverUserLine("前の依頼", now.Add(-15*time.Minute)),
		carryoverModelLine("前の回答", 200000, 0, 0, at),
	}, at)

	rc, out, errb := run(t, home, []string{"-c", "-C", oldConv, "今回の依頼"})
	if rc != config.ExitOK {
		t.Fatalf("rc = %d, want 0\nstderr: %s", rc, errb)
	}
	args := callArgs(t, callDir, 1)
	if hasArg(args, "--continue") || hasArg(args, "--conversation") {
		t.Errorf("switch must drop both --continue and --conversation: %v", args)
	}
	wantHandoff := carryoverHandoffPath(home, oldConv, now)
	prompt := callPrompt(t, callDir, 1)
	if !strings.Contains(prompt, wantHandoff) || !strings.Contains(prompt, "今回の依頼") {
		t.Errorf("prompt missing handoff path/current request: %q", prompt)
	}
	raw := parseResultMap(t, out)
	if raw["previous_conversation_id"] != oldConv || raw["handoff_file"] != wantHandoff {
		t.Errorf("result mismatch: prev=%v handoff=%v", raw["previous_conversation_id"], raw["handoff_file"])
	}
}

func TestCarryoverHandoffSymlinkDoesNotOverwriteTarget(t *testing.T) {
	home := newHome(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	freezeNow(t, now)
	useCarryoverStub(t, home)
	const oldConv = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const newConv = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	t.Setenv("STUB_CONV", newConv)

	at := now.Add(-10 * time.Minute)
	writeCarryoverTranscript(t, home, oldConv, []string{
		carryoverUserLine("前の依頼", now.Add(-15*time.Minute)),
		carryoverModelLine("前の回答", 200000, 0, 0, at),
	}, at)

	baseHandoff := carryoverHandoffPath(home, oldConv, now)
	if err := os.MkdirAll(filepath.Dir(baseHandoff), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(target, []byte("do not touch"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, baseHandoff); err != nil {
		t.Fatal(err)
	}

	rc, out, errb := run(t, home, []string{"-C", oldConv, "今回の依頼"})
	if rc != config.ExitOK {
		t.Fatalf("rc = %d, want 0\nstderr: %s", rc, errb)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read symlink target: %v", err)
	}
	if string(got) != "do not touch" {
		t.Errorf("symlink target was modified: %q", got)
	}
	wantHandoff := strings.TrimSuffix(baseHandoff, ".md") + "-2.md"
	raw := parseResultMap(t, out)
	if raw["handoff_file"] != wantHandoff {
		t.Errorf("handoff_file = %v, want numbered fallback %q", raw["handoff_file"], wantHandoff)
	}
	if _, err := os.Stat(wantHandoff); err != nil {
		t.Errorf("numbered handoff not written: %v", err)
	}
}

func TestCarryoverHandoffSameSecondKeepsBothFiles(t *testing.T) {
	home := newHome(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	const oldConv = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	dir := filepath.Join(home, ".gemini", "antigravity-cli", "handoff")

	first, err := writeCarryoverHandoff(dir, oldConv, now, "first content")
	if err != nil {
		t.Fatalf("first write: %v", err)
	}
	second, err := writeCarryoverHandoff(dir, oldConv, now, "second content")
	if err != nil {
		t.Fatalf("second write: %v", err)
	}
	if first == second {
		t.Fatalf("both writes used the same path %q", first)
	}
	wantFirst := filepath.Join(dir, oldConv+"-20261230_120000.md")
	wantSecond := filepath.Join(dir, oldConv+"-20261230_120000-2.md")
	if first != wantFirst || second != wantSecond {
		t.Errorf("paths = %q, %q; want %q, %q", first, second, wantFirst, wantSecond)
	}
	if data, err := os.ReadFile(first); err != nil || string(data) != "first content" {
		t.Errorf("first handoff = %q (err=%v), want first content", data, err)
	}
	if data, err := os.ReadFile(second); err != nil || string(data) != "second content" {
		t.Errorf("second handoff = %q (err=%v), want second content", data, err)
	}
}

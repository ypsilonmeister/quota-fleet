package adapter

// Parsing of claude's `--output-format stream-json` output (Issue #208). agent.log keeps
// the raw events; they are converted when read. Whether a log is a stream log is decided
// by its content, so older text logs and custom templates keep working.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	// claudeLiveReadBytes is the least amount of raw log read for the live view: events
	// are far larger than the text shown for them.
	claudeLiveReadBytes      = 512 << 10
	claudeToolArgRunes       = 500
	claudeToolResultLines    = 20
	claudeToolResultBytes    = 2 << 10
	claudeOmittedPartialLine = "[quota-fleet: partial line omitted]"
)

func isClaudeAgent(agent string) bool {
	return strings.ToLower(strings.TrimSpace(agent)) == "claude"
}

type claudeEvent struct {
	Type    string          `json:"type"`
	Parent  string          `json:"parent_tool_use_id"`
	Message claudeMessage   `json:"message"`
	Event   claudeDelta     `json:"event"`
	Result  json.RawMessage `json:"result"`
	Errors  []string        `json:"errors"`
	IsError bool            `json:"is_error"`
}

type claudeMessage struct {
	ID      string          `json:"id"`
	Content json.RawMessage `json:"content"`
}

type claudeBlock struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	Thinking string          `json:"thinking"`
	Name     string          `json:"name"`
	Input    json.RawMessage `json:"input"`
	Content  json.RawMessage `json:"content"`
	IsError  bool            `json:"is_error"`
}

// claudeDelta is the API event carried by a stream_event.
type claudeDelta struct {
	Type         string      `json:"type"`
	Index        int         `json:"index"`
	ContentBlock claudeBlock `json:"content_block"`
	Delta        struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Thinking string `json:"thinking"`
	} `json:"delta"`
}

type claudeLine struct {
	text  string
	event *claudeEvent // nil for a line that is not an event
}

// parseClaudeEvent reads one line as an event: a JSON object with string `type` and
// `session_id`. Key order is not fixed, so the line has to be parsed.
func parseClaudeEvent(line string) *claudeEvent {
	if !strings.HasPrefix(strings.TrimSpace(line), "{") {
		return nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(line), &fields) != nil {
		return nil
	}
	for _, key := range []string{"type", "session_id"} {
		if !bytes.HasPrefix(fields[key], []byte(`"`)) {
			return nil
		}
	}
	ev := &claudeEvent{}
	// A field of an unexpected type is skipped; the rest of the event is still read.
	_ = json.Unmarshal([]byte(line), ev)
	return ev
}

func isClaudeFragment(line string) bool {
	return strings.HasPrefix(line, `{"`) && !json.Valid([]byte(line))
}

// classifyClaudeLines splits a log into events and other lines and drops broken JSON:
// anywhere in a stream log, and only as the last non-empty line otherwise.
func classifyClaudeLines(raw []string) (lines []claudeLine, events int) {
	for _, text := range raw {
		text = strings.TrimSuffix(text, "\r")
		ev := parseClaudeEvent(text)
		if ev != nil {
			events++
		}
		lines = append(lines, claudeLine{text: text, event: ev})
	}
	if events > 0 {
		return slices.DeleteFunc(lines, func(l claudeLine) bool { return l.event == nil && isClaudeFragment(l.text) }), events
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i].text) == "" {
			continue
		}
		if isClaudeFragment(lines[i].text) {
			lines = slices.Delete(lines, i, i+1)
		}
		break
	}
	return lines, 0
}

func joinClaudeLines(lines []claudeLine) string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l.text
	}
	return strings.Join(out, "\n")
}

// stripClaudeFragment returns a log without events minus a half-written JSON line.
func stripClaudeFragment(raw string) string {
	lines, _ := classifyClaudeLines(strings.Split(raw, "\n"))
	return joinClaudeLines(lines)
}

// body is the final answer of a result event, or its errors when there is none.
func (e *claudeEvent) body() string {
	var result string
	if json.Unmarshal(e.Result, &result) == nil && result != "" {
		return result
	}
	return strings.Join(e.Errors, "\n")
}

// claudeFinalReport keeps what text output would have printed: the answer of the last
// result event in its place among the lines that are not events. ok is false for a log
// without events.
func claudeFinalReport(raw string) (string, bool) {
	lines, events := classifyClaudeLines(strings.Split(raw, "\n"))
	if events == 0 {
		return "", false
	}
	last := -1
	for i, l := range lines {
		if l.event != nil && l.event.Type == "result" {
			last = i
		}
	}
	var out []string
	for i, l := range lines {
		switch {
		case l.event == nil:
			out = append(out, l.text)
		case i == last:
			out = append(out, l.event.body())
		}
	}
	return strings.Join(out, "\n"), true
}

// claudeReport converts the collected tail of agent.log for Evidence.FinalReport.
func claudeReport(raw string) string {
	if report, ok := claudeFinalReport(raw); ok {
		return strings.TrimSpace(report)
	}
	return strings.TrimSpace(stripClaudeFragment(raw))
}

type claudePartial struct {
	parent     string
	index      int
	kind       string // text, thinking or tool
	name, text string
}

type claudeRenderer struct {
	// filter, when set, rewrites every piece of text before it is cut (masking for the
	// inspection bundle). The live view leaves it nil.
	filter  func(string) string
	out     []string
	partial []*claudePartial // blocks not yet confirmed by an assistant event, oldest first
	// The text blocks of the last assistant message outside subagents.
	answerID string
	answer   []string
}

func (r *claudeRenderer) mask(s string) string {
	if r.filter == nil {
		return s
	}
	return r.filter(s)
}

func (r *claudeRenderer) add(s string) {
	if s = strings.TrimRight(s, "\n"); strings.TrimSpace(s) != "" {
		r.out = append(r.out, s)
	}
}

func claudeKind(blockType string) string {
	switch blockType {
	case "text", "thinking":
		return blockType
	case "tool_use", "server_tool_use", "mcp_tool_use":
		return "tool"
	}
	return ""
}

func claudeBlocks(content json.RawMessage) []claudeBlock {
	var blocks []claudeBlock
	_ = json.Unmarshal(content, &blocks)
	return blocks
}

func (r *claudeRenderer) event(e *claudeEvent) {
	switch e.Type {
	case "assistant":
		r.assistant(e)
	case "user":
		for _, b := range claudeBlocks(e.Message.Content) {
			if b.Type == "tool_result" {
				r.add(renderClaudeToolResult(b, r.filter))
			}
		}
	case "stream_event":
		r.stream(e)
	case "result":
		body := r.mask(e.body())
		switch {
		case e.IsError:
			r.add("[error] " + body)
		case !r.repeatsAnswer(body):
			r.add(body)
		}
	}
}

func (r *claudeRenderer) assistant(e *claudeEvent) {
	if e.Parent == "" && (e.Message.ID == "" || e.Message.ID != r.answerID) {
		r.answerID, r.answer = e.Message.ID, nil
	}
	for _, b := range claudeBlocks(e.Message.Content) {
		kind := claudeKind(b.Type)
		// The event has no index and arrives before content_block_stop, so it confirms
		// the oldest block of its kind.
		if i := slices.IndexFunc(r.partial, func(p *claudePartial) bool { return p.parent == e.Parent && p.kind == kind }); i >= 0 {
			r.partial = slices.Delete(r.partial, i, i+1)
		}
		b.Text, b.Thinking, b.Name = r.mask(b.Text), r.mask(b.Thinking), r.mask(b.Name)
		switch kind {
		case "text":
			if e.Parent == "" {
				r.answer = append(r.answer, b.Text)
			}
			r.add(b.Text)
		case "thinking":
			if strings.TrimSpace(b.Thinking) != "" {
				r.add("[thinking] " + b.Thinking)
			}
		case "tool":
			r.add("[tool] " + b.Name + ": " + claudeToolArg(b.Input, r.filter))
		}
	}
}

func (r *claudeRenderer) repeatsAnswer(body string) bool {
	body = strings.TrimSpace(body)
	if len(r.answer) == 0 {
		return false
	}
	for _, s := range []string{r.answer[len(r.answer)-1], strings.Join(r.answer, ""), strings.Join(r.answer, "\n")} {
		if strings.TrimSpace(s) == body {
			return true
		}
	}
	return false
}

func (r *claudeRenderer) block(parent string, index int) *claudePartial {
	for _, p := range r.partial {
		if p.parent == parent && p.index == index {
			return p
		}
	}
	p := &claudePartial{parent: parent, index: index}
	r.partial = append(r.partial, p)
	return p
}

func (r *claudeRenderer) stream(e *claudeEvent) {
	ev := e.Event
	switch ev.Type {
	case "message_start":
		r.partial = slices.DeleteFunc(r.partial, func(p *claudePartial) bool { return p.parent == e.Parent })
	case "content_block_start":
		if kind := claudeKind(ev.ContentBlock.Type); kind != "" {
			p := r.block(e.Parent, ev.Index)
			p.kind, p.name = kind, ev.ContentBlock.Name
		}
	case "content_block_delta":
		var kind, text string
		switch ev.Delta.Type {
		case "text_delta":
			kind, text = "text", ev.Delta.Text
		case "thinking_delta":
			kind, text = "thinking", ev.Delta.Thinking
		case "input_json_delta":
			kind = "tool" // the arguments are shown once the call is complete
		default:
			return
		}
		p := r.block(e.Parent, ev.Index)
		p.kind = kind
		p.text += text
	}
}

func (r *claudeRenderer) String() string {
	for _, p := range r.partial {
		p.name, p.text = r.mask(p.name), r.mask(p.text)
		switch {
		case p.kind == "tool":
			r.add(strings.TrimSpace("[tool] "+p.name) + " …")
		case strings.TrimSpace(p.text) == "":
		case p.kind == "thinking":
			r.add("[thinking] " + p.text)
		default:
			r.add(p.text)
		}
	}
	r.partial = nil
	if len(r.out) == 0 {
		return ""
	}
	return strings.Join(r.out, "\n") + "\n"
}

func claudeToolArg(input json.RawMessage, filter func(string) string) string {
	var args map[string]any
	arg := ""
	if json.Unmarshal(input, &args) == nil {
		for _, key := range []string{"command", "file_path", "pattern", "path", "url", "query", "description", "prompt"} {
			if s, ok := args[key].(string); ok && s != "" {
				arg = s
				break
			}
		}
	}
	if arg == "" {
		var compact bytes.Buffer
		if json.Compact(&compact, input) == nil {
			arg = compact.String()
		}
	}
	if filter != nil {
		arg = filter(arg)
	}
	n := 0
	for i := range arg {
		if n == claudeToolArgRunes {
			return arg[:i] + "…"
		}
		n++
	}
	return arg
}

func renderClaudeToolResult(b claudeBlock, filter func(string) string) string {
	var text string
	if json.Unmarshal(b.Content, &text) != nil {
		var parts []string
		for _, c := range claudeBlocks(b.Content) {
			if c.Type == "text" {
				parts = append(parts, c.Text)
			} else {
				parts = append(parts, "["+c.Type+"]")
			}
		}
		text = strings.Join(parts, "\n")
	}
	if filter != nil {
		text = filter(text)
	}
	text = strings.TrimRight(text, "\n")
	shown := text
	if lines := strings.SplitAfter(shown, "\n"); len(lines) > claudeToolResultLines {
		shown = strings.Join(lines[:claudeToolResultLines], "")
	}
	if len(shown) > claudeToolResultBytes {
		end := claudeToolResultBytes
		for end > 0 && !utf8.RuneStart(shown[end]) {
			end--
		}
		shown = shown[:end]
	}
	label := "[result]"
	if b.IsError {
		label = "[error]"
	}
	out := label + " " + strings.TrimRight(shown, "\n")
	if omitted := text[len(shown):]; omitted != "" {
		out += fmt.Sprintf("\n… (%d lines, %d bytes omitted)", len(strings.Split(strings.TrimPrefix(omitted, "\n"), "\n")), len(omitted))
	}
	return out
}

// renderClaudeStream turns a log into the live view. truncated says that raw is the tail of
// a longer file, whose first line is then partial. ok is false for a whole log without
// events.
func renderClaudeStream(raw string, truncated bool) (string, bool) {
	return renderClaudeStreamFiltered(raw, truncated, nil)
}

func renderClaudeStreamFiltered(raw string, truncated bool, filter func(string) string) (string, bool) {
	split := strings.Split(raw, "\n")
	omitted := false
	if truncated && parseClaudeEvent(strings.TrimSuffix(split[0], "\r")) == nil {
		split, omitted = split[1:], true
	}
	lines, events := classifyClaudeLines(split)
	if events == 0 {
		if !truncated {
			return "", false
		}
		// Never fall back to the raw text here: the cut line can be a huge event.
		rest := joinClaudeLines(lines)
		if omitted {
			rest = claudeOmittedPartialLine + "\n" + rest
		}
		if filter != nil {
			rest = filter(rest)
		}
		return rest, true
	}
	r := claudeRenderer{filter: filter}
	for _, l := range lines {
		if l.event != nil {
			r.event(l.event)
		} else {
			r.add(r.mask(l.text))
		}
	}
	return r.String(), true
}

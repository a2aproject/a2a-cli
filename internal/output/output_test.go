// Copyright 2026 The A2A Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package output

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

func TestPrintEventStructuredResume(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		schema string
		want   string
	}{
		{
			name:   "numbered approval",
			schema: `{"type":"object","properties":{"option":{"type":"string"},"seq":{"const":2}},"required":["option"]}`,
			want:   `--data-part '{"option":"<option>","seq":2}'`,
		},
		{
			name:   "generic constants including null and false",
			schema: `{"type":"object","properties":{"answer":{"type":"string"},"nonce":{"const":"question-2"},"empty":{"const":null},"enabled":{"const":false}},"required":["answer"]}`,
			want:   `--data-part '{"answer":"<answer>","empty":null,"enabled":false,"nonce":"question-2"}'`,
		},
		{
			name:   "required constant is not replaced with a placeholder",
			schema: `{"type":"object","properties":{"seq":{"const":2}},"required":["seq"]}`,
			want:   `--data-part '{"seq":2}'`,
		},
		{
			name:   "schema without constants retains text reply",
			schema: `{"type":"object","properties":{"option":{"type":"string"}},"required":["option"]}`,
			want:   `"<reply>"`,
		},
		{
			name:   "array schema retains text reply",
			schema: `{"type":"array","properties":{"seq":{"const":2}}}`,
			want:   `"<reply>"`,
		},
		{
			name:   "malformed properties retains text reply",
			schema: `{"type":"object","properties":[],"required":["seq"]}`,
			want:   `"<reply>"`,
		},
		{
			name:   "malformed required retains text reply",
			schema: `{"type":"object","properties":{"seq":{"const":2}},"required":"seq"}`,
			want:   `"<reply>"`,
		},
		{
			name:   "non-object property is skipped",
			schema: `{"type":"object","properties":{"seq":{"const":2},"ignored":[],"option":{"type":"string"}},"required":["option"]}`,
			want:   `--data-part '{"option":"<option>","seq":2}'`,
		},
		{
			name:   "apostrophes and shell substitutions remain literal",
			schema: `{"type":"object","properties":{"nonce":{"const":"it's $HOME ` + "`id`" + `"}}}`,
			want:   `--data-part '{"nonce":"it'"'"'s $HOME ` + "`id`" + `"}'`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var schema any
			if err := json.Unmarshal([]byte(tt.schema), &schema); err != nil {
				t.Fatalf("json.Unmarshal() error = %v, want nil", err)
			}
			part := a2a.NewDataPart(schema)
			part.Metadata = map[string]any{
				"https://github.com/a2aproject/experimental-ext-structured-input/tree/main/v1": map[string]any{"type": "input_schema"},
			}
			task := &a2a.Task{ID: "task-1", Status: a2a.TaskStatus{State: a2a.TaskStateInputRequired, Message: &a2a.Message{Parts: a2a.ContentParts{part}}}}
			var out bytes.Buffer
			printer := NewPrinter(&out, ModeText)
			if err := printer.PrintEvent(task); err != nil {
				t.Fatalf("Printer.PrintEvent() error = %v, want nil", err)
			}
			if !strings.HasPrefix(out.String(), "Task:     task-1\nStatus:   input-required\n") {
				t.Fatalf("Printer.PrintEvent() = %q, want task and status before resume hint", out.String())
			}
			_, got, found := strings.Cut(out.String(), "Resume:     ")
			if !found {
				t.Fatalf("Printer.PrintEvent() = %q, want resume hint", out.String())
			}
			want := "a2a send --task-id task-1 " + tt.want + "\n"
			if diff := cmp.Diff(want, got); diff != "" {
				t.Fatalf("Printer.PrintEvent() wrong result (-want +got) diff = %s", diff)
			}
		})
	}
}

func TestPrintTable(t *testing.T) {
	t.Parallel()

	headers := []string{"NAME", "VERSION", "PATH"}

	tests := []struct {
		name string
		rows [][]string
		want string
	}{
		{
			name: "aligns headers and rows into columns",
			rows: [][]string{
				{"foo", "1.0.0", "/bin/foo"},
				{"barbar", "-", "/usr/local/bin/barbar"},
			},
			want: "NAME    VERSION  PATH\n" +
				"foo     1.0.0    /bin/foo\n" +
				"barbar  -        /usr/local/bin/barbar\n",
		},
		{
			name: "no rows writes only the header",
			rows: nil,
			want: "NAME  VERSION  PATH\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			p := NewPrinter(&buf, ModeText)
			if err := p.PrintTable(headers, tt.rows); err != nil {
				t.Fatalf("PrintTable() error = %v, want nil", err)
			}
			if diff := cmp.Diff(tt.want, buf.String()); diff != "" {
				t.Fatalf("PrintTable() wrong result (-want +got) diff = %s", diff)
			}
		})
	}
}

func TestMessageTextFileParts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		part *a2a.Part
		want string
	}{
		{
			name: "named and typed bytes",
			part: &a2a.Part{Content: a2a.Raw([]byte("sixteen bytes!!!")), Filename: "report.txt", MediaType: "text/plain"},
			want: "file: report.txt (text/plain, 16 B)",
		},
		{
			name: "unnamed bytes still show size",
			part: &a2a.Part{Content: a2a.Raw([]byte("sixteen bytes!!!"))},
			want: "file: (16 B)",
		},
		{
			name: "typed bytes without a name still show type and size",
			part: &a2a.Part{Content: a2a.Raw([]byte("sixteen bytes!!!")), MediaType: "application/octet-stream"},
			want: "file: (application/octet-stream, 16 B)",
		},
		{
			name: "url with name and type",
			part: &a2a.Part{Content: a2a.URL("https://example.com/report.pdf"), Filename: "report.pdf", MediaType: "application/pdf"},
			want: "file: report.pdf (application/pdf, https://example.com/report.pdf)",
		},
		{
			name: "url without name or type",
			part: &a2a.Part{Content: a2a.URL("https://example.com/blob")},
			want: "file: (https://example.com/blob)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := MessageText(&a2a.Message{Parts: a2a.ContentParts{tt.part}})
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Fatalf("MessageText() wrong result (-want +got) diff = %s", diff)
			}
		})
	}
}

func TestPrintEventTextOutputDataParts(t *testing.T) {
	t.Parallel()

	toolCall := a2a.NewDataPart(map[string]any{"toolCall": map[string]any{"id": "call-1", "kind": "execute"}})
	schema := a2a.NewDataPart(map[string]any{"type": "object"})
	agentMessage := func(parts ...*a2a.Part) *a2a.Message {
		return &a2a.Message{Role: a2a.MessageRoleAgent, Parts: parts}
	}

	tests := []struct {
		name  string
		event a2a.Event
		want  string
	}{
		{
			name: "task status message shows only text",
			event: &a2a.Task{ID: "task-1", Status: a2a.TaskStatus{
				State:   a2a.TaskStateWorking,
				Message: agentMessage(a2a.NewTextPart("Permission required: ls."), toolCall, a2a.NewTextPart("Reply with one of: once, reject."), schema),
			}},
			want: "Task:     task-1\nStatus:   working\n  Permission required: ls. Reply with one of: once, reject.\n",
		},
		{
			name: "task history shows only text",
			event: &a2a.Task{ID: "task-1", Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}, History: []*a2a.Message{
				agentMessage(a2a.NewTextPart("Running ls"), toolCall),
			}},
			want: "Task:     task-1\nStatus:   completed\nHistory:\n  [agent] Running ls\n",
		},
		{
			name: "task history keeps user data and hides agent data",
			event: &a2a.Task{ID: "task-1", Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}, History: []*a2a.Message{
				{Role: a2a.MessageRoleUser, Parts: a2a.ContentParts{a2a.NewTextPart("Process this order"), a2a.NewDataPart(map[string]any{"order_id": "order-1"})}},
				agentMessage(a2a.NewTextPart("Running ls"), toolCall),
			}},
			want: "Task:     task-1\nStatus:   completed\nHistory:\n  [user] Process this order {\"order_id\":\"order-1\"}\n  [agent] Running ls\n",
		},
		{
			name: "user message keeps data next to text",
			event: &a2a.Message{Role: a2a.MessageRoleUser, Parts: a2a.ContentParts{
				a2a.NewTextPart("Process this order"), a2a.NewDataPart(map[string]any{"order_id": "order-1"}),
			}},
			want: "[user] Process this order {\"order_id\":\"order-1\"}\n",
		},
		{
			name: "status update shows only text",
			event: &a2a.TaskStatusUpdateEvent{Status: a2a.TaskStatus{
				State:   a2a.TaskStateWorking,
				Message: agentMessage(a2a.NewTextPart("Running ls"), toolCall),
			}},
			want: "[status] working: Running ls\n",
		},
		{
			name:  "message shows only text",
			event: agentMessage(a2a.NewTextPart("Done"), toolCall),
			want:  "[agent] Done\n",
		},
		{
			name:  "message keeps file parts next to text",
			event: agentMessage(a2a.NewTextPart("Report"), &a2a.Part{Content: a2a.URL("https://example.com/r.pdf")}, toolCall),
			want:  "[agent] Report file: (https://example.com/r.pdf)\n",
		},
		{
			name:  "data-only message keeps its data",
			event: agentMessage(a2a.NewDataPart(map[string]any{"total": 3})),
			want:  "[agent] {\"total\":3}\n",
		},
		{
			name:  "blank text keeps file and data parts",
			event: agentMessage(a2a.NewTextPart(""), &a2a.Part{Content: a2a.URL("https://example.com/r.pdf")}, schema),
			want:  "[agent]  file: (https://example.com/r.pdf) {\"type\":\"object\"}\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			printer := NewPrinter(&out, ModeText)
			if err := printer.PrintEvent(tt.event); err != nil {
				t.Fatalf("Printer.PrintEvent() error = %v, want nil", err)
			}
			if diff := cmp.Diff(tt.want, out.String()); diff != "" {
				t.Fatalf("Printer.PrintEvent() wrong result (-want +got) diff = %s", diff)
			}
		})
	}
}

func TestPrintEventBlankTextPreservesData(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"", " \t\n", "\u00a0\u2003"} {
		message := &a2a.Message{Role: a2a.MessageRoleAgent, Parts: a2a.ContentParts{
			a2a.NewTextPart(text), a2a.NewDataPart(map[string]any{"forecast_count": 3}),
		}}
		for _, event := range []a2a.Event{
			message,
			&a2a.Task{ID: "task-1", Status: a2a.TaskStatus{State: a2a.TaskStateCompleted, Message: message}},
			&a2a.Task{ID: "task-1", Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}, History: []*a2a.Message{message}},
			&a2a.TaskStatusUpdateEvent{Status: a2a.TaskStatus{State: a2a.TaskStateCompleted, Message: message}},
		} {
			t.Run(fmt.Sprintf("%T/%q", event, text), func(t *testing.T) {
				t.Parallel()
				var out bytes.Buffer
				if err := NewPrinter(&out, ModeText).PrintEvent(event); err != nil {
					t.Fatalf("Printer.PrintEvent() error = %v, want nil", err)
				}
				if !strings.Contains(out.String(), `{"forecast_count":3}`) {
					t.Fatalf("Printer.PrintEvent() = %q, want structured data preserved", out.String())
				}
			})
		}
	}
}

func TestPrintEventStreamsArtifactTextInline(t *testing.T) {
	t.Parallel()

	info := a2a.TaskInfo{TaskID: "t1", ContextID: "c1"}
	chunk := func(id a2a.ArtifactID, text string, appendChunk, last bool) *a2a.TaskArtifactUpdateEvent {
		e := a2a.NewArtifactUpdateEvent(info, id, a2a.NewTextPart(text))
		e.Append, e.LastChunk = appendChunk, last
		return e
	}

	tests := []struct {
		name   string
		events []a2a.Event
		want   string
	}{
		{
			name: "appended chunks continue the line until a status update",
			events: []a2a.Event{
				chunk("a1", "Hel", false, false),
				chunk("a1", "lo wor", true, false),
				chunk("a1", "ld", true, false),
				a2a.NewStatusUpdateEvent(info, a2a.TaskStateCompleted, nil),
			},
			want: "[artifact] Hello world\n[status] completed\n",
		},
		{
			name: "last chunk ends the line without doubling a trailing newline",
			events: []a2a.Event{
				chunk("a1", "line one\n", false, false),
				chunk("a1", "line two\n", true, true),
				a2a.NewStatusUpdateEvent(info, a2a.TaskStateCompleted, nil),
			},
			want: "[artifact] line one\nline two\n[status] completed\n",
		},
		{
			name: "a new artifact starts a new line",
			events: []a2a.Event{
				chunk("a1", "first", false, false),
				chunk("a2", "second", false, false),
			},
			want: "[artifact] first\n[artifact] second\n",
		},
		{
			name: "an append to another artifact is labeled",
			events: []a2a.Event{
				chunk("a1", "first", false, false),
				chunk("a2", " more", true, false),
			},
			want: "[artifact] first\n[artifact+]  more\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			p := NewPrinter(&buf, ModeText)
			for _, e := range tt.events {
				if err := p.PrintEvent(e); err != nil {
					t.Fatalf("PrintEvent() error = %v, want nil", err)
				}
			}
			if err := p.Flush(); err != nil {
				t.Fatalf("Flush() error = %v, want nil", err)
			}
			if diff := cmp.Diff(tt.want, buf.String()); diff != "" {
				t.Fatalf("PrintEvent() wrong result (-want +got) diff = %s", diff)
			}
		})
	}
}

func TestTaskArtifactTextConcatenatesChunks(t *testing.T) {
	t.Parallel()

	task := &a2a.Task{
		ID:     "t1",
		Status: a2a.TaskStatus{State: a2a.TaskStateCompleted},
		Artifacts: []*a2a.Artifact{{
			ID:   "a1",
			Name: "response",
			Parts: a2a.ContentParts{
				a2a.NewTextPart("Hel"),
				a2a.NewTextPart("lo"),
				a2a.NewDataPart(map[string]any{"k": "v"}),
			},
		}},
	}
	var buf bytes.Buffer
	if err := NewPrinter(&buf, ModeText).PrintEvent(task); err != nil {
		t.Fatalf("PrintEvent() error = %v, want nil", err)
	}
	want := "Task:     t1\nStatus:   completed\nArtifacts:\n  [response] Hello {\"k\":\"v\"}\n"
	if diff := cmp.Diff(want, buf.String()); diff != "" {
		t.Fatalf("PrintEvent() wrong result (-want +got) diff = %s", diff)
	}
}

func TestPrintCardInterfaces(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		interfaces []*a2a.AgentInterface
		want       string
	}{
		{
			name: "same binding at different protocol versions",
			interfaces: []*a2a.AgentInterface{
				{URL: "https://example.com/a2a/v03", ProtocolBinding: a2a.TransportProtocolJSONRPC, ProtocolVersion: "0.3"},
				{URL: "https://example.com/a2a", ProtocolBinding: a2a.TransportProtocolJSONRPC, ProtocolVersion: "1.0"},
			},
			want: "Interfaces:\n" +
				"  JSONRPC (A2A v0.3)     https://example.com/a2a/v03\n" +
				"  JSONRPC (A2A v1.0)     https://example.com/a2a\n",
		},
		{
			name: "interface without protocol version",
			interfaces: []*a2a.AgentInterface{
				{URL: "https://example.com/rest", ProtocolBinding: a2a.TransportProtocolHTTPJSON},
			},
			want: "Interfaces:\n" +
				"  HTTP+JSON              https://example.com/rest\n",
		},
		{
			name: "interfaces with and without tenant",
			interfaces: []*a2a.AgentInterface{
				{URL: "https://example.com/a2a", ProtocolBinding: a2a.TransportProtocolJSONRPC, ProtocolVersion: "1.0", Tenant: "acme"},
				{URL: "https://example.com/rest", ProtocolBinding: a2a.TransportProtocolHTTPJSON, ProtocolVersion: "1.0"},
			},
			want: "Interfaces:\n" +
				"  JSONRPC (A2A v1.0)     https://example.com/a2a  (tenant: acme)\n" +
				"  HTTP+JSON (A2A v1.0)   https://example.com/rest\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			p := NewPrinter(&buf, ModeText)
			card := &a2a.AgentCard{Name: "Example Agent", Version: "1.0.0", SupportedInterfaces: tt.interfaces}
			if err := p.PrintCard(card); err != nil {
				t.Fatalf("PrintCard() error = %v, want nil", err)
			}
			want := "Name:         Example Agent\n" +
				"Version:      1.0.0\n" +
				tt.want +
				"Streaming:    false\n"
			if diff := cmp.Diff(want, buf.String()); diff != "" {
				t.Fatalf("PrintCard() wrong result (-want +got) diff = %s", diff)
			}
		})
	}
}

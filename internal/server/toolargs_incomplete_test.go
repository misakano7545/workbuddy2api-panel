package server

// 流尾工具调用完整性观测（issue 同族：Hermes「只有思考没有正文」）：
// 上游把 tool_call 参数剪在半截但末帧 usage 齐全时，只能靠累计分片后校验 JSON 发现。

import (
	"strings"
	"testing"
	"time"
)

func TestStatsReaderToolArgsComplete(t *testing.T) {
	s := newChatStatsReaderSince(strings.NewReader(""), time.Now())
	feedStatsLines(s,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"exec_command","arguments":"{\"cmd\":"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls\"}"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
	)
	if got := s.IncompleteToolCalls(); len(got) != 0 {
		t.Fatalf("参数分片拼完整后不应报警：%v", got)
	}
}

func TestStatsReaderToolArgsCut(t *testing.T) {
	s := newChatStatsReaderSince(strings.NewReader(""), time.Now())
	feedStatsLines(s,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"exec_command","arguments":"{\"cmd\":"}}]},"finish_reason":null}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":583}}`,
	)
	got := s.IncompleteToolCalls()
	if len(got) != 1 || got[0] != "exec_command" {
		t.Fatalf("半截参数应报 exec_command：%v", got)
	}
}

// 缺 index 的中转：首片按 id 归位，延续片无 index/id 归到最近一个调用。
func TestStatsReaderToolArgsNoIndex(t *testing.T) {
	s := newChatStatsReaderSince(strings.NewReader(""), time.Now())
	feedStatsLines(s,
		`data: {"choices":[{"delta":{"tool_calls":[{"id":"call_9","function":{"name":"read_file","arguments":"{\"p\":"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"\"a.txt\"}"}}]}}]}`,
	)
	if got := s.IncompleteToolCalls(); len(got) != 0 {
		t.Fatalf("缺 index 的分片也应按 id 归位拼完整：%v", got)
	}
}

// 缺函数名（只有 arguments）客户端同样派发不了，算不完整。
func TestStatsReaderToolArgsMissingName(t *testing.T) {
	s := newChatStatsReaderSince(strings.NewReader(""), time.Now())
	feedStatsLines(s,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"arguments":"{}"}}]}}]}`,
	)
	if got := s.IncompleteToolCalls(); len(got) != 1 || got[0] != "i:0" {
		t.Fatalf("缺函数名应报 i:0：%v", got)
	}
}

package main

import (
	"strings"
	"testing"
)

func TestRender(t *testing.T) {
	out := render([]string{"第一行很长很长", "abcdefghij", "第三行"}, 9, 3)
	want := "\x1b[H第一行很\x1b[K\r\nabcdefgh\x1b[K\r\n\x1b[J" // 宽 9 留 1 列；高 3 只画 2 行
	if out != want {
		t.Fatalf("%q", out)
	}
	if strings.Contains(render([]string{"x"}, 10, 0), "x") {
		t.Fatal("zero height should draw nothing")
	}
}

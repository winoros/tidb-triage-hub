package model

import "testing"

func TestReproductionSteps(t *testing.T) {
	sql := "```sql\n### not a heading\nselect 1;\n```"
	for _, tc := range []struct{ body, want string }{
		{"### 1. Minimal reproduce step (Required)\r\n<!-- a step by step guide for reproducing the bug. -->\r\n" + sql + "\n### 2. What did you expect?", sql},
		{"## Steps to reproduce\n#### Setup\nCreate table t\n#### Query\nScan t\n## Actual result", "#### Setup\nCreate table t\n#### Query\nScan t"},
		{"1. What did you do?\n1. Run query\n2. Repeat query\n2. What did you expect to see?", "1. Run query\n2. Repeat query"},
		{"### 复现步骤\n运行查询", "运行查询"},
		{"```\n## Steps to reproduce\nexample\n```", ""},
		{"### Minimal reproduce step\n<!-- a step by step guide for reproducing the bug. -->", ""},
	} {
		if got := ReproductionSteps(tc.body); got != tc.want {
			t.Errorf("ReproductionSteps(%q) = %q, want %q", tc.body, got, tc.want)
		}
	}
}

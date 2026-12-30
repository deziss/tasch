package daemon

import (
	"testing"

	pb "github.com/deziss/tasch/api/v1"
)

func TestMaskCommand(t *testing.T) {
	for in, want := range map[string]string{
		"train.py --epochs 5":                      "train.py --epochs 5",
		"app --db-password hunter2 --port 80":      "app --db-password *** --port 80",
		"HF_TOKEN=abc python t.py":                 "HF_TOKEN=*** python t.py",
		`curl -H "Authorization: Bearer abc" x`:    `curl -H "Authorization: Bearer ***" x`,
		"psql postgres://u:pw@db/x":                "psql postgres://u:***@db/x",
		"python tokenizer.py --out /data/tok.json": "python tokenizer.py --out /data/tok.json",
	} {
		if got := maskCommand(in); got != want {
			t.Errorf("maskCommand(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLogLinesHideCredentialsBeforeTheCut(t *testing.T) {
	lines, _ := mcpLogLines([]*pb.LogMessage{
		{Message: "token 5 of 10"},
		{Message: "connecting to redis://u:pw@cache:6379 with API_KEY=abc"},
	})
	if got := lines[0]["message"]; got != "token 5 of 10" {
		t.Errorf("prose was changed: %q", got)
	}
	if got := lines[1]["message"]; got != "connecting to redis://u:***@cache:6379 with API_KEY=***" {
		t.Errorf("credentials shown: %q", got)
	}
}

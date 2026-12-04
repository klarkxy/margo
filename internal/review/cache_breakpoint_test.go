package review

import (
	"testing"

	"github.com/klarkxy/margo/internal/llm"
)

func TestInitialPartsCacheL1(t *testing.T) {
	common := CommonPrompts{Repository: "repo-rules", Change: "diff-body"}

	survey := surveyInitialParts(common, "survey-task")
	if survey[0].Cache {
		t.Fatal("surveyInitialParts should not mark L1 Cache=true")
	}
	if !survey[1].Cache {
		t.Fatal("surveyInitialParts should mark L2 Cache=true")
	}

	group := initialParts(common, "group-task")
	if !group[0].Cache || !group[1].Cache {
		t.Fatalf("initialParts should mark both L1 and L2 Cache=true, got L1=%v L2=%v", group[0].Cache, group[1].Cache)
	}
}

func TestMarkLastPartCacheSkipsThinking(t *testing.T) {
	msgs := []llm.Message{
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartText, Text: "hi"}}},
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartText, Text: "summary"},
			{Kind: llm.PartReasoning, Text: "internal"},
		}},
	}
	marked := markLastPartCache(msgs)
	if !marked[1].Parts[0].Cache {
		t.Fatal("expected last non-reasoning part to be marked Cache=true")
	}
	if marked[1].Parts[1].Cache {
		t.Fatal("reasoning part must not be marked Cache=true")
	}
	if msgs[1].Parts[0].Cache {
		t.Fatal("markLastPartCache must not mutate caller slice")
	}
}

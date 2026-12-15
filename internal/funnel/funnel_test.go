package funnel

import (
	"context"
	"io"
	"testing"

	"github.com/lcommit/codeshow/internal/review"
)

func TestExecuteRefusesWithoutApproval(t *testing.T) {
	p := &Plan{Summary: &review.Summary{Title: "x"}, Command: []string{"false"}}
	if err := Execute(context.Background(), p, review.Approval{}, io.Discard); err == nil {
		t.Fatal("funnel without approval")
	}
}

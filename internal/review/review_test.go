package review

import "testing"

func TestApprovalIsBoundToSummary(t *testing.T) {
	s := &Summary{Title: "t", Facts: [][2]string{{"Repo", "a"}}, Checklist: []string{"x"}}
	id := s.ID()
	if (Approval{}).Approves(id) || (Approval{}).Approves("") {
		t.Fatal("zero approval approves")
	}
	a := Approval{id: id}
	if !a.Approves(id) {
		t.Fatal("approval does not approve its own summary")
	}
	s.Facts[0][1] = "b" // anything shown changes → old approval is void
	if a.Approves(s.ID()) {
		t.Fatal("approval survives a changed summary")
	}
}

package main

import "testing"

func TestCompareFindsCompleteBipartiteMatching(t *testing.T) {
	want := [][]string{{"1", "1"}, {"1", "1.018"}}
	got := [][]string{{"1", "1.009"}, {"1.009", "1"}}

	if deltas := compare(want, got, 5); len(deltas) != 0 {
		t.Fatalf("compatible rows reported as mismatches: %v", deltas)
	}
}

func TestCompareRejectsIncompleteMatching(t *testing.T) {
	want := [][]string{{"1", "1"}, {"1", "1.018"}}
	got := [][]string{{"1", "1.009"}, {"1.009", "2"}}

	deltas := compare(want, got, 5)
	if len(deltas) == 0 {
		t.Fatal("incompatible rows accepted")
	}
}

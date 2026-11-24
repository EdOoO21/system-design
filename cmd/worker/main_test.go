package main

import "testing"

func TestWorkerConcurrency(t *testing.T) {
	cases := []struct {
		value string
		want  int
	}{
		{"", 8},
		{"1", 1},
		{"6", 6},
		{"8", 8},
		{"64", 64},
		{"0", 0},
		{"-1", 0},
		{"65", 0},
		{"eight", 0},
	}
	for _, tc := range cases {
		t.Run(tc.value, func(t *testing.T) {
			n, err := workerConcurrency(tc.value)
			wantError := tc.want == 0
			if n != tc.want || (err != nil) != wantError {
				t.Fatalf("workerConcurrency(%q) = %d, %v", tc.value, n, err)
			}
		})
	}
}

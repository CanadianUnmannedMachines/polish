package devices

import "testing"

func TestRoundRobinAcrossBatches(t *testing.T) {
	w := &worker{queues: map[string][]int64{}}
	for i := int64(1); i <= 4; i++ {
		w.push("big", i) // a long repeated batch
	}
	w.push("retest", 100)
	w.push("retest", 101)
	var got []int64
	for {
		id, ok := w.pop()
		if !ok {
			break
		}
		got = append(got, id)
	}
	want := []int64{1, 100, 2, 101, 3, 4}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}

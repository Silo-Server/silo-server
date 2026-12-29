package metadata

import (
	"context"
	"slices"
	"testing"
)

// matchQueueClaims lists a directory's due jobs once and leases them one by
// one, while other servers and scans change the queue.
func TestMatchQueueClaims(t *testing.T) {
	upTo := func(n int) (jobs []int) {
		for job := 1; job <= n; job++ {
			jobs = append(jobs, job)
		}
		return jobs
	}
	for _, tc := range []struct {
		name  string
		lists [][]int // what is due each time; the last repeats
		held  []int   // jobs that others hold
		want  []int

		wantLists, maxLeases int
	}{
		{"a job due after another worker found the queue empty is claimed",
			[][]int{{1, 2}, {}, {3}, {}}, nil, []int{1, 2, 3}, 5, 3},
		{"jobs taken elsewhere are passed over",
			[][]int{{1, 2, 3, 4}, {}}, []int{1, 3}, []int{2, 4}, 4, 4},
		{"jobs that stay locked end the drain",
			[][]int{{1, 2}}, []int{1, 2}, nil, 3, 6},
		{"jobs behind many locked ones are found without trying or listing those for each",
			[][]int{upTo(5000), {}}, upTo(4990), upTo(5000)[4990:], 4, 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var list matchQueueList[int]
			var got, due []int
			lists, leases := 0, 0
			claim := matchQueueClaims(&list, matchQueueSource[int, int]{
				list: func(context.Context) ([]int, error) {
					lists++
					due = tc.lists[min(lists, len(tc.lists))-1]
					return due, nil
				},
				lease: func(_ context.Context, jobs []int) ([]int, error) {
					leases++
					for _, job := range jobs {
						if slices.Contains(due, job) && !slices.Contains(tc.held, job) {
							return []int{job}, nil
						}
					}
					return nil, nil
				},
				key: func(job int) int { return job },
			})
			for idle := 0; idle < 3; { // three workers find the queue empty
				jobs, err := claim(t.Context(), 1)
				if err != nil {
					t.Fatal(err)
				}
				if len(jobs) == 0 {
					idle++
				}
				got = append(got, jobs...)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("claimed %v, want %v", got, tc.want)
			}
			if lists != tc.wantLists || leases > tc.maxLeases {
				t.Errorf("listed the queue %d times and asked for a job %d times, want %d and at most %d", lists, leases, tc.wantLists, tc.maxLeases)
			}
		})
	}
}

// Workers that all meet jobs others hold must not each read the queue again to
// find the same.
func TestMatchQueueClaimsShareARead(t *testing.T) {
	var list matchQueueList[int]
	var claim matchQueueClaim[int]
	lists, others := 0, 7
	claim = matchQueueClaims(&list, matchQueueSource[int, int]{
		list: func(context.Context) ([]int, error) {
			lists++
			return []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, nil
		},
		lease: func(ctx context.Context, _ []int) ([]int, error) {
			if others > 0 { // the next worker claims before this one goes on
				others--
				if jobs, err := claim(ctx, 1); err != nil || len(jobs) > 0 {
					t.Errorf("claimed %v, %v; want nothing", jobs, err)
				}
			}
			return nil, nil
		},
		key: func(job int) int { return job },
	})
	if jobs, err := claim(t.Context(), 1); err != nil || len(jobs) > 0 {
		t.Errorf("claimed %v, %v; want nothing", jobs, err)
	}
	if lists != 2 {
		t.Errorf("eight workers listed the queue %d times, want twice", lists)
	}
}

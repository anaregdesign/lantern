package streamcancel

import (
	"context"
	"testing"
	"time"
)

func TestInterruptWithdrawsOnlyOwnedRequest(t *testing.T) {
	parent := context.Background()
	request, cancel := context.WithTimeout(parent, time.Minute)
	defer cancel()
	bound, _ := request.Deadline()
	ctx := WithInterrupt(request, cancel)
	if got, ok := ctx.Deadline(); !ok || !got.Equal(bound) {
		t.Fatal("interruption changed the existing deadline")
	}
	if !Interrupt(ctx) {
		t.Fatal("owned interruption capability missing")
	}
	if !Interrupt(ctx) {
		t.Fatal("repeated owned interruption capability missing")
	}
	if request.Err() != context.Canceled || parent.Err() != nil {
		t.Fatal("interruption did not stay within the owned request")
	}
	if Interrupt(parent) {
		t.Fatal("unowned context acquired an interruption capability")
	}
}

func TestBoundReadAndWriteHonorsEarlierProtocolDeadline(t *testing.T) {
	wall := time.Now().Add(time.Minute)
	read := wall.Add(-100 * time.Millisecond)
	parent, releaseParent := context.WithDeadline(t.Context(), wall)
	defer releaseParent()
	for _, tc := range []struct {
		name     string
		protocol time.Time
		write    time.Time
	}{
		{name: "owner", protocol: wall},
		{name: "protocol", protocol: read.Add(-time.Second), write: read.Add(-time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request, releaseRequest := context.WithDeadline(parent, tc.protocol)
			defer releaseRequest()
			var write time.Time
			request = WithWriteDeadline(request, read, wall, func(next time.Time) error {
				write = next
				return nil
			})
			bounded, cancel, err := BoundReadAndWrite(request)
			if err != nil || cancel == nil {
				t.Fatalf("bind transport read/write = %v", err)
			}
			defer cancel()
			got, _ := bounded.Deadline()
			want := read
			if tc.protocol.Before(read) {
				want = tc.protocol
			}
			if !got.Equal(want) || !write.Equal(tc.write) {
				t.Fatalf("read and write deadlines = %v, %v, want %v, %v", got, write, want, tc.write)
			}
			cancel()
			if request.Err() != nil || parent.Err() != nil {
				t.Fatal("closing processing canceled the output owner")
			}
		})
	}
}

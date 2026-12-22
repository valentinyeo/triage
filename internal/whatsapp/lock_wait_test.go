package whatsapp

import (
	"reflect"
	"testing"
)

func TestArgsWait(t *testing.T) {
	for _, tc := range []struct {
		wait LockWait
		want string
	}{
		{NoLockWait, "0s"},
		{PausedLockWait, "15s"},
		{DefaultLockWait, "30s"},
		{LockWait{}, "30s"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			if tc.wait.String() != tc.want {
				t.Fatalf("String() = %q, want %q", tc.wait.String(), tc.want)
			}
			store := "/fake/store"
			sub := []string{"send", "text", "--message", "fake"}
			want := []string{"--json", "--store", store, "--lock-wait", tc.want, "send", "text", "--message", "fake"}
			if got := ArgsWait(store, Send, tc.wait, sub); !reflect.DeepEqual(got, want) {
				t.Fatalf("send = %v, want %v", got, want)
			}
			want = []string{"--json", "--store", store, "--read-only", "send", "text", "--message", "fake"}
			if got := ArgsWait(store, Read, tc.wait, sub); !reflect.DeepEqual(got, want) {
				t.Fatalf("read = %v, want %v", got, want)
			}
		})
	}
}

func TestArgsWaitEmptyStore(t *testing.T) {
	want := []string{"--json", "--store", "", "--lock-wait", "30s", "send", "text"}
	if got := ArgsWait("", Send, DefaultLockWait, []string{"send", "text"}); !reflect.DeepEqual(got, want) {
		t.Fatalf("empty store = %v, want %v", got, want)
	}
}

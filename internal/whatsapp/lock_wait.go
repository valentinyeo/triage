package whatsapp

type LockWait struct{ s string }

var (
	NoLockWait      = LockWait{"0s"}
	PausedLockWait  = LockWait{"15s"}
	DefaultLockWait = LockWait{"30s"}
)

func (w LockWait) String() string {
	if w.s == "" {
		return DefaultLockWait.s
	}
	return w.s
}

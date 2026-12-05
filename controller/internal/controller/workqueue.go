package controller

import "time"

type WorkQueue interface {
	Add(key string)
	// AddAfter adds key once delay has passed (e.g. to look at a flow's
	// pods again when a failure grace period ends).
	AddAfter(key string, delay time.Duration)
	Get() (string, time.Duration, bool)
	Forget(key string)
	Retry(key string)
	Len() int
	Shutdown()
}

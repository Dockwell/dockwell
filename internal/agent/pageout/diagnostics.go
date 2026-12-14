// SPDX-License-Identifier: AGPL-3.0-only

package pageout

import "sync/atomic"

// Attempt is one MADV_PAGEOUT call captured by the transfer load test.
// A negative RSS value means procfs did not supply a sample.
type Attempt struct {
	Bytes            uintptr
	Result           string
	RssFileBeforeKiB int64
	RssFileAfterKiB  int64
}

type testObservation struct {
	report   func(Attempt)
	failures atomic.Uint64
}

var testObserver atomic.Pointer[testObservation]

// ObserveForTest reports each pageout attempt and returns access to the running
// failure count. The caller enables it only for transfer load diagnostics.
func ObserveForTest(report func(Attempt)) (failures func() uint64, stop func()) {
	observation := &testObservation{report: report}
	testObserver.Store(observation)
	return observation.failures.Load, func() { testObserver.CompareAndSwap(observation, nil) }
}

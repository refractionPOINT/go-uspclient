package uspclient

import (
	"sync"

	"github.com/refractionPOINT/go-uspclient/protocol"
)

// CrashReport is a report of a previous crash of this process, for example
// what the Go runtime wrote through debug.SetCrashOutput before the process
// died, waiting to be handed to the cloud.
//
// Set the same *CrashReport in the ClientOptions of every client the process
// creates. The first client to have a connection accepted delivers it, in its
// connection header, and no other connection carries it.
type CrashReport struct {
	mu          sync.Mutex
	text        string
	isClaimed   bool
	onDelivered func()
}

// NewCrashReport wraps a report for delivery. A report longer than
// protocol.MaxCrashReportSize is cut there: the Go runtime prints the reason
// and the faulting goroutine first, so the start is the part to keep.
// onDelivered, if not nil, is called once, after the cloud accepted the
// connection that carried the report; use it to delete the stored copy.
// An empty report yields nil, which is valid to set in ClientOptions.
func NewCrashReport(report string, onDelivered func()) *CrashReport {
	if report == "" {
		return nil
	}
	if len(report) > protocol.MaxCrashReportSize {
		report = report[:protocol.MaxCrashReportSize]
	}
	return &CrashReport{text: report, onDelivered: onDelivered}
}

// claim reserves the report for one connection attempt. The caller must
// call release if and only if ok is true.
func (r *CrashReport) claim() (report string, ok bool) {
	if r == nil {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.text == "" || r.isClaimed {
		return "", false
	}
	r.isClaimed = true
	return r.text, true
}

// release ends a claim. An undelivered report goes back to being available
// to the next connection attempt of any client.
func (r *CrashReport) release(isDelivered bool) {
	r.mu.Lock()
	r.isClaimed = false
	var onDelivered func()
	if isDelivered {
		r.text = ""
		onDelivered = r.onDelivered
		r.onDelivered = nil
	}
	r.mu.Unlock()
	if onDelivered != nil {
		onDelivered()
	}
}

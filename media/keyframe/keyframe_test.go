package keyframe

import (
	"testing"
	"time"

	"github.com/pion/rtcp"
)

var t0 = time.Unix(1000, 0)

func at(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }

func newTest(fir bool) *Requester {
	return NewRequester(Config{
		SenderSSRC: 1, MediaSSRC: 2, UseFIR: fir,
		MinInterval: 300 * time.Millisecond, RetryTimeout: time.Second,
	})
}

func TestIdle(t *testing.T) {
	r := newTest(false)
	if _, ok := r.Next(); ok {
		t.Fatal("idle requester reports a due time")
	}
	if r.Poll(at(0)) != nil {
		t.Fatal("idle requester produced a packet")
	}
}

func TestFirstRequestImmediate(t *testing.T) {
	r := newTest(false)
	r.Request(at(0))
	pli, ok := r.Poll(at(0)).(*rtcp.PictureLossIndication)
	if !ok || pli.SenderSSRC != 1 || pli.MediaSSRC != 2 {
		t.Fatalf("got %#v", pli)
	}
}

func TestCoalesce(t *testing.T) {
	r := newTest(false)
	for i := 0; i < 5; i++ {
		r.Request(at(i))
	}
	if r.Poll(at(5)) == nil {
		t.Fatal("no packet")
	}
	if r.Poll(at(5)) != nil {
		t.Fatal("pending requests produced a second packet")
	}
	r.Request(at(10))
	r.Request(at(20))
	if r.Poll(at(400)) != nil {
		t.Fatal("request during outstanding request was not coalesced")
	}
}

func TestRateLimit(t *testing.T) {
	r := newTest(false)
	r.Request(at(0))
	r.Poll(at(0))
	r.KeyframeReceived(at(50))
	r.Request(at(100))
	due, ok := r.Next()
	if !ok || !due.Equal(at(300)) {
		t.Fatalf("Next = %v %v, want %v", due, ok, at(300))
	}
	if r.Poll(at(299)) != nil {
		t.Fatal("sent before min interval")
	}
	if r.Poll(at(300)) == nil {
		t.Fatal("not sent at min interval")
	}
}

func TestRequestAfterIntervalSentImmediately(t *testing.T) {
	r := newTest(false)
	r.Request(at(0))
	r.Poll(at(0))
	r.KeyframeReceived(at(100))
	r.Request(at(500))
	if r.Poll(at(500)) == nil {
		t.Fatal("not sent immediately")
	}
}

func TestRetry(t *testing.T) {
	r := newTest(false)
	r.Request(at(0))
	r.Poll(at(0))
	due, ok := r.Next()
	if !ok || !due.Equal(at(1000)) {
		t.Fatalf("Next = %v %v, want %v", due, ok, at(1000))
	}
	if r.Poll(at(999)) != nil {
		t.Fatal("retried early")
	}
	if r.Poll(at(1000)) == nil {
		t.Fatal("no retry")
	}
	due, _ = r.Next()
	if !due.Equal(at(2000)) {
		t.Fatalf("second retry due %v", due)
	}
}

func TestRetryRespectsMinInterval(t *testing.T) {
	r := NewRequester(Config{MinInterval: time.Second, RetryTimeout: time.Millisecond})
	r.Request(at(0))
	if r.Poll(at(0)) == nil {
		t.Fatal("no initial request")
	}
	due, ok := r.Next()
	if !ok || !due.Equal(at(1000)) {
		t.Fatalf("Next = %v %v, want %v", due, ok, at(1000))
	}
	if r.Poll(at(1)) != nil || r.Poll(at(999)) != nil {
		t.Fatal("retried before min interval")
	}
	if r.Poll(at(1000)) == nil {
		t.Fatal("no retry at min interval")
	}
	due, ok = r.Next()
	if !ok || !due.Equal(at(2000)) {
		t.Fatalf("Next after retry = %v %v, want %v", due, ok, at(2000))
	}
}

func TestClearOnKeyframe(t *testing.T) {
	r := newTest(false)
	r.Request(at(0))
	r.Poll(at(0))
	r.KeyframeReceived(at(100))
	if _, ok := r.Next(); ok {
		t.Fatal("awaiting not cleared")
	}
	if r.Poll(at(5000)) != nil {
		t.Fatal("retry after keyframe")
	}

	r.Request(at(6000))
	r.KeyframeReceived(at(6001))
	if r.Poll(at(6002)) != nil {
		t.Fatal("pending not cleared")
	}
}

func TestFIRSequence(t *testing.T) {
	r := newTest(true)
	for i := 0; i < 3; i++ {
		r.Request(at(i * 1000))
		fir, ok := r.Poll(at(i * 1000)).(*rtcp.FullIntraRequest)
		if !ok {
			t.Fatal("not a FIR")
		}
		if fir.SenderSSRC != 1 || fir.MediaSSRC != 2 || len(fir.FIR) != 1 ||
			fir.FIR[0].SSRC != 2 || fir.FIR[0].SequenceNumber != uint8(i) {
			t.Fatalf("got %#v", fir)
		}
		r.KeyframeReceived(at(i*1000 + 10))
	}
}

func TestFIRRetryIncrementsAndWraps(t *testing.T) {
	r := newTest(true)
	r.firSeq = 255
	r.Request(at(0))
	a := r.Poll(at(0)).(*rtcp.FullIntraRequest)
	b := r.Poll(at(1000)).(*rtcp.FullIntraRequest)
	if a.FIR[0].SequenceNumber != 255 || b.FIR[0].SequenceNumber != 0 {
		t.Fatalf("seq %d then %d", a.FIR[0].SequenceNumber, b.FIR[0].SequenceNumber)
	}
}

func TestSetFIR(t *testing.T) {
	r := newTest(false)
	r.SetFIR(true)
	r.Request(at(0))
	if _, ok := r.Poll(at(0)).(*rtcp.FullIntraRequest); !ok {
		t.Fatal("not a FIR")
	}
}

func TestDefaults(t *testing.T) {
	r := NewRequester(Config{})
	if r.cfg.MinInterval != DefaultMinInterval || r.cfg.RetryTimeout != DefaultRetryTimeout {
		t.Fatalf("%+v", r.cfg)
	}
}

func TestRequests(t *testing.T) {
	pkts := []rtcp.Packet{
		&rtcp.ReceiverReport{SSRC: 9},
		&rtcp.PictureLossIndication{SenderSSRC: 9, MediaSSRC: 5},
		&rtcp.FullIntraRequest{SenderSSRC: 9, FIR: []rtcp.FIREntry{{SSRC: 5, SequenceNumber: 1}, {SSRC: 6, SequenceNumber: 2}}},
	}
	got := Requests(pkts)
	if len(got) != 2 || got[0] != 5 || got[1] != 6 {
		t.Fatalf("got %v", got)
	}

	raw, err := rtcp.Marshal(pkts)
	if err != nil {
		t.Fatal(err)
	}
	got, err = RequestsFromBytes(raw)
	if err != nil || len(got) != 2 {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := RequestsFromBytes([]byte{1, 2}); err == nil {
		t.Fatal("expected error")
	}
}

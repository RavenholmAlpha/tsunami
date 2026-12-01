package control

import (
	"context"
	"io"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tsunami-protocol/tsunami/pkg/protocol"
)

// Direction identifies traffic direction from the user's perspective.
type Direction string

const (
	DirectionUpload   Direction = "upload"
	DirectionDownload Direction = "download"
)

// Limiter applies runtime speed limits.
type Limiter interface {
	Wait(ctx context.Context, user *protocol.UserInfo, direction Direction, n int) error
}

// UsageRecorder records runtime traffic usage.
type UsageRecorder interface {
	Record(user *protocol.UserInfo, direction Direction, n int)
}

// TrafficPolicy wires usage accounting and limiting into relay paths.
type TrafficPolicy struct {
	Limiter Limiter
	Usage   UsageRecorder
	Context context.Context
}

// WrapReader wraps a reader with accounting and limit enforcement.
func (p TrafficPolicy) WrapReader(r io.Reader, user *protocol.UserInfo, direction Direction) io.Reader {
	if r == nil {
		return nil
	}
	effLimiter := p.Limiter
	var bucket *limiterBucket
	var rateBps int64
	if ul, ok := effLimiter.(*UserLimiter); ok {
		if ul == nil || user == nil {
			effLimiter = nil
		} else if rate := userLimitBps(user); rate <= 0 {
			effLimiter = nil
		} else {
			bucket = ul.bucketFor(user.Identity(), rate)
			rateBps = rate
		}
	}
	if effLimiter == nil && p.Usage == nil {
		return r
	}
	effPolicy := p
	effPolicy.Limiter = effLimiter
	tr := trafficReader{
		reader:    r,
		policy:    effPolicy,
		user:      user,
		direction: direction,
		bucket:    bucket,
		rateBps:   rateBps,
	}
	if tracker, ok := p.Usage.(*UsageTracker); ok && tracker != nil && user != nil {
		tr.counter = tracker.counterFor(user)
	}
	if stream, ok := r.(*protocol.Stream); ok {
		return &trafficStreamReader{trafficReader: tr, stream: stream}
	}
	return &tr
}

// WrapReadWriteCloser wraps a stream where reads are user uploads and writes
// are user downloads.
func (p TrafficPolicy) WrapReadWriteCloser(rwc io.ReadWriteCloser, user *protocol.UserInfo) io.ReadWriteCloser {
	if rwc == nil {
		return nil
	}
	effLimiter := p.Limiter
	var bucket *limiterBucket
	var rateBps int64
	if ul, ok := effLimiter.(*UserLimiter); ok {
		if ul == nil || user == nil {
			effLimiter = nil
		} else if rate := userLimitBps(user); rate <= 0 {
			effLimiter = nil
		} else {
			bucket = ul.bucketFor(user.Identity(), rate)
			rateBps = rate
		}
	}
	if effLimiter == nil && p.Usage == nil {
		return rwc
	}
	effPolicy := p
	effPolicy.Limiter = effLimiter
	trw := &trafficReadWriteCloser{
		rwc:     rwc,
		policy:  effPolicy,
		user:    user,
		bucket:  bucket,
		rateBps: rateBps,
	}
	if tracker, ok := p.Usage.(*UsageTracker); ok && tracker != nil && user != nil {
		trw.counter = tracker.counterFor(user)
	}
	return trw
}

type preframedSingleWriter interface {
	WritePreframedSingle(framed []byte, payloadLen int) error
}

type trafficReader struct {
	reader    io.Reader
	policy    TrafficPolicy
	user      *protocol.UserInfo
	direction Direction
	counter   *usageCounter
	bucket    *limiterBucket
	rateBps   int64
	waitTimer *time.Timer
}

func (r *trafficReader) accountAndLimit(n int) error {
	if n <= 0 {
		return nil
	}
	if r.bucket != nil {
		if wait := r.bucket.reserve(r.rateBps, n); wait > 0 {
			if err := waitWithTimer(r.policy.Context, &r.waitTimer, wait); err != nil {
				return err
			}
		}
	} else if r.policy.Limiter != nil {
		if err := r.policy.wait(r.user, r.direction, n); err != nil {
			return err
		}
	}
	if r.counter != nil {
		switch r.direction {
		case DirectionUpload:
			r.counter.uploadBytes.Add(int64(n))
		case DirectionDownload:
			r.counter.downloadBytes.Add(int64(n))
		}
	} else {
		r.policy.record(r.user, r.direction, n)
	}
	return nil
}

func (r *trafficReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		if limitErr := r.accountAndLimit(n); limitErr != nil {
			return n, limitErr
		}
	}
	return n, err
}

type trafficStreamReader struct {
	trafficReader
	stream *protocol.Stream
}

func (r *trafficStreamReader) WriteTo(w io.Writer) (int64, error) {
	return r.stream.WriteToObserved(w, r.accountAndLimit)
}

type trafficReadWriteCloser struct {
	rwc        io.ReadWriteCloser
	policy     TrafficPolicy
	user       *protocol.UserInfo
	counter    *usageCounter
	bucket     *limiterBucket
	rateBps    int64
	readTimer  *time.Timer
	writeTimer *time.Timer
}

func (rw *trafficReadWriteCloser) waitDir(direction Direction, timer **time.Timer, n int) error {
	if n <= 0 {
		return nil
	}
	if rw.bucket != nil {
		if wait := rw.bucket.reserve(rw.rateBps, n); wait > 0 {
			return waitWithTimer(rw.policy.Context, timer, wait)
		}
		return nil
	}
	return rw.policy.wait(rw.user, direction, n)
}

func (rw *trafficReadWriteCloser) Read(p []byte) (int, error) {
	n, err := rw.rwc.Read(p)
	if n > 0 {
		if waitErr := rw.waitDir(DirectionUpload, &rw.readTimer, n); waitErr != nil {
			return n, waitErr
		}
		if rw.counter != nil {
			rw.counter.uploadBytes.Add(int64(n))
		} else {
			rw.policy.record(rw.user, DirectionUpload, n)
		}
	}
	return n, err
}

func (rw *trafficReadWriteCloser) Write(p []byte) (int, error) {
	if len(p) > 0 {
		if err := rw.waitDir(DirectionDownload, &rw.writeTimer, len(p)); err != nil {
			return 0, err
		}
	}
	n, err := rw.rwc.Write(p)
	if n > 0 {
		if rw.counter != nil {
			rw.counter.downloadBytes.Add(int64(n))
		} else {
			rw.policy.record(rw.user, DirectionDownload, n)
		}
	}
	return n, err
}

// WritePreframedSingle forwards pre-framed UoT/stream writes to the underlying
// protocol.Stream while preserving download limiting and usage accounting.
func (rw *trafficReadWriteCloser) WritePreframedSingle(framed []byte, payloadLen int) error {
	if payloadLen <= 0 {
		return nil
	}
	if err := rw.waitDir(DirectionDownload, &rw.writeTimer, payloadLen); err != nil {
		return err
	}
	if pf, ok := rw.rwc.(preframedSingleWriter); ok {
		err := pf.WritePreframedSingle(framed, payloadLen)
		if err == nil {
			if rw.counter != nil {
				rw.counter.downloadBytes.Add(int64(payloadLen))
			} else {
				rw.policy.record(rw.user, DirectionDownload, payloadLen)
			}
		}
		return err
	}
	n, err := rw.rwc.Write(framed[protocol.FrameHeaderLen : protocol.FrameHeaderLen+payloadLen])
	if n > 0 {
		if rw.counter != nil {
			rw.counter.downloadBytes.Add(int64(n))
		} else {
			rw.policy.record(rw.user, DirectionDownload, n)
		}
	}
	return err
}

func (rw *trafficReadWriteCloser) Close() error {
	return rw.rwc.Close()
}

func waitWithTimer(ctx context.Context, timer **time.Timer, wait time.Duration) error {
	if wait <= 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	t := *timer
	if t == nil {
		t = time.NewTimer(wait)
		*timer = t
	} else {
		t.Reset(wait)
	}
	select {
	case <-ctx.Done():
		if !t.Stop() {
			select {
			case <-t.C:
			default:
			}
		}
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (p TrafficPolicy) wait(user *protocol.UserInfo, direction Direction, n int) error {
	if p.Limiter == nil || n <= 0 {
		return nil
	}
	ctx := p.Context
	if ctx == nil {
		ctx = context.Background()
	}
	return p.Limiter.Wait(ctx, user, direction, n)
}

func (p TrafficPolicy) record(user *protocol.UserInfo, direction Direction, n int) {
	if p.Usage == nil || n <= 0 {
		return
	}
	p.Usage.Record(user, direction, n)
}

// UsageDelta is one user's usage over a reporting interval.
type UsageDelta struct {
	UserID        string
	UploadBytes   int64
	DownloadBytes int64
}

type usageCounter struct {
	userID        string
	uploadBytes   atomic.Int64
	_             [56]byte // prevent cache-line false sharing between upload and download goroutines
	downloadBytes atomic.Int64
}

// UsageTracker accumulates per-user usage deltas for panel reporting.
type UsageTracker struct {
	mu     sync.RWMutex
	deltas map[string]*usageCounter
}

// NewUsageTracker creates an empty usage tracker.
func NewUsageTracker() *UsageTracker {
	return &UsageTracker{deltas: make(map[string]*usageCounter)}
}

func (t *UsageTracker) counterFor(user *protocol.UserInfo) *usageCounter {
	key := user.Identity()
	t.mu.RLock()
	counter := t.deltas[key]
	t.mu.RUnlock()
	if counter != nil {
		return counter
	}

	t.mu.Lock()
	counter = t.deltas[key]
	if counter == nil {
		counter = &usageCounter{userID: key}
		t.deltas[key] = counter
	}
	t.mu.Unlock()
	return counter
}

// Record records usage for one user.
func (t *UsageTracker) Record(user *protocol.UserInfo, direction Direction, n int) {
	if t == nil || user == nil || n <= 0 {
		return
	}
	counter := t.counterFor(user)
	switch direction {
	case DirectionUpload:
		counter.uploadBytes.Add(int64(n))
	case DirectionDownload:
		counter.downloadBytes.Add(int64(n))
	}
}

// Snapshot returns current deltas without resetting them.
func (t *UsageTracker) Snapshot() []UsageDelta {
	if t == nil {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return cloneUsageDeltas(t.deltas)
}

// SnapshotAndReset atomically drains each user's counters in place without
// invalidating cached per-stream counter pointers.
func (t *UsageTracker) SnapshotAndReset() []UsageDelta {
	if t == nil {
		return nil
	}
	t.mu.RLock()
	deltas := make([]UsageDelta, 0, len(t.deltas))
	for _, counter := range t.deltas {
		if counter == nil {
			continue
		}
		up := counter.uploadBytes.Swap(0)
		down := counter.downloadBytes.Swap(0)
		if up == 0 && down == 0 {
			continue
		}
		deltas = append(deltas, UsageDelta{
			UserID:        counter.userID,
			UploadBytes:   up,
			DownloadBytes: down,
		})
	}
	t.mu.RUnlock()
	sort.Slice(deltas, func(i, j int) bool {
		return deltas[i].UserID < deltas[j].UserID
	})
	return deltas
}

// Restore merges previously drained deltas back into the tracker. It is used
// when a panel rejects or times out a reporting request, so no accepted usage
// is silently lost while new traffic continues to be recorded.
func (t *UsageTracker) Restore(deltas []UsageDelta) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, delta := range deltas {
		if delta.UserID == "" || (delta.UploadBytes == 0 && delta.DownloadBytes == 0) {
			continue
		}
		current := t.deltas[delta.UserID]
		if current == nil {
			current = &usageCounter{userID: delta.UserID}
			t.deltas[delta.UserID] = current
		}
		current.uploadBytes.Add(delta.UploadBytes)
		current.downloadBytes.Add(delta.DownloadBytes)
	}
}

func cloneUsageDeltas(source map[string]*usageCounter) []UsageDelta {
	deltas := make([]UsageDelta, 0, len(source))
	for _, counter := range source {
		if counter == nil {
			continue
		}
		up := counter.uploadBytes.Load()
		down := counter.downloadBytes.Load()
		if up == 0 && down == 0 {
			continue
		}
		deltas = append(deltas, UsageDelta{
			UserID:        counter.userID,
			UploadBytes:   up,
			DownloadBytes: down,
		})
	}
	sort.Slice(deltas, func(i, j int) bool {
		return deltas[i].UserID < deltas[j].UserID
	})
	return deltas
}

type limiterBucket struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

// UserLimiter is a per-user token-bucket limiter with per-user lock granularity.
type UserLimiter struct {
	mu      sync.RWMutex
	buckets map[string]*limiterBucket
}

// NewUserLimiter creates a per-user limiter.
func NewUserLimiter() *UserLimiter {
	return &UserLimiter{buckets: make(map[string]*limiterBucket)}
}

// Wait blocks until n bytes are allowed for the user.
func (l *UserLimiter) Wait(ctx context.Context, user *protocol.UserInfo, direction Direction, n int) error {
	if l == nil || user == nil || n <= 0 {
		return nil
	}

	rate := userLimitBps(user)
	if rate <= 0 {
		return nil
	}

	if ctx == nil {
		ctx = context.Background()
	}

	wait := l.reserve(user.Identity(), rate, n)
	if wait <= 0 {
		return nil
	}

	timer := time.NewTimer(wait)
	select {
	case <-ctx.Done():
		timer.Stop()
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (l *UserLimiter) bucketFor(key string, rateBps int64) *limiterBucket {
	l.mu.RLock()
	bucket := l.buckets[key]
	l.mu.RUnlock()
	if bucket != nil {
		return bucket
	}

	rate := float64(rateBps)
	now := time.Now()
	burst := rate
	if burst < 64*1024 {
		burst = 64 * 1024
	}
	l.mu.Lock()
	bucket = l.buckets[key]
	if bucket == nil {
		bucket = &limiterBucket{
			rate:   rate,
			burst:  burst,
			tokens: burst,
			last:   now,
		}
		l.buckets[key] = bucket
	}
	l.mu.Unlock()
	return bucket
}

func (l *UserLimiter) reserve(key string, rateBps int64, n int) time.Duration {
	return l.bucketFor(key, rateBps).reserve(rateBps, n)
}

func (bucket *limiterBucket) reserve(rateBps int64, n int) time.Duration {
	rate := float64(rateBps)
	now := time.Now()
	bucket.mu.Lock()
	defer bucket.mu.Unlock()

	if bucket.rate != rate {
		burst := rate
		if burst < 64*1024 {
			burst = 64 * 1024
		}
		bucket.rate = rate
		bucket.burst = burst
		bucket.tokens = burst
		bucket.last = now
	}

	elapsed := now.Sub(bucket.last).Seconds()
	if elapsed > 0 {
		bucket.tokens += elapsed * bucket.rate
		if bucket.tokens > bucket.burst {
			bucket.tokens = bucket.burst
		}
		bucket.last = now
	}

	bucket.tokens -= float64(n)
	if bucket.tokens >= 0 {
		return 0
	}

	seconds := -bucket.tokens / bucket.rate
	return time.Duration(seconds * float64(time.Second))
}

func userLimitBps(user *protocol.UserInfo) int64 {
	if user.SpeedLimitBps > 0 {
		return user.SpeedLimitBps
	}
	if user.Bandwidth > 0 {
		return int64(user.Bandwidth) * 1000 * 1000 / 8
	}
	return 0
}

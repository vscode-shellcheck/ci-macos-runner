package pool

import "sync"

// SlotPool enforces a host-wide concurrency cap across all architecture scale sets
// and notifies registered listeners whenever a VM slot is freed.
type SlotPool struct {
	mu       sync.Mutex
	capacity int
	inUse    int
	onFree   []func()
}

func NewSlotPool(capacity int) *SlotPool {
	return &SlotPool{capacity: capacity}
}

func (p *SlotPool) TryAcquire() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inUse >= p.capacity {
		return false
	}
	p.inUse++
	return true
}

func (p *SlotPool) Release() {
	p.mu.Lock()
	if p.inUse > 0 {
		p.inUse--
	}
	callbacks := make([]func(), len(p.onFree))
	copy(callbacks, p.onFree)
	p.mu.Unlock()

	for _, fn := range callbacks {
		fn()
	}
}

func (p *SlotPool) InUse() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inUse
}

func (p *SlotPool) OnFree(fn func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.onFree = append(p.onFree, fn)
}

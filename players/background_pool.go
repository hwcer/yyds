package players

import (
	"context"
	"sync"

	"github.com/hwcer/cosgo/scc"
	"github.com/hwcer/cosgo/uuid"
	"github.com/hwcer/logger"
	"github.com/hwcer/yyds/errors"
)

// 普通业务按 UID 计数，每一批都要执行。扫描任务按实例去重，可在停服时跳过。
var backgrounds backgroundPool

type backgroundPool struct {
	mu      sync.Mutex
	users   map[string]int
	queue   chan *background
	pending sync.Map // *player.Player -> *background，仅心跳和回收
	wg      sync.WaitGroup
}

// begin 在排队或等玩家锁之前登记。只在准入时检查一次，Flush 等待已准入的业务。
func (s *backgroundPool) begin(uid string) error {
	Shutdown.Occupied.Add()
	if err := Available(); err != nil {
		Shutdown.Occupied.Sub()
		return err
	}
	if !uuid.IsValid(uid) {
		Shutdown.Occupied.Sub()
		return errors.ErrArgEmpty
	}
	s.mu.Lock()
	if s.users == nil {
		s.users = make(map[string]int)
	}
	s.users[uid]++
	s.mu.Unlock()
	return nil
}

func (s *backgroundPool) end(uid string) {
	s.mu.Lock()
	s.users[uid]--
	if s.users[uid] == 0 {
		delete(s.users, uid)
	}
	s.mu.Unlock()
	Shutdown.Occupied.Sub()
}

func (s *backgroundPool) busy(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.users[key] > 0
}

func backgroundWorkers() int {
	if n := Options.MigrateWorker; n > 0 {
		return n
	}
	return 4
}

func (s *backgroundPool) start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue = make(chan *background, 1024)
	for range backgroundWorkers() {
		s.wg.Add(1)
		scc.CGO(s.process)
	}
}

// stop 在全局 SCC 取消后收尾。正常停服时已准入的业务已由 Flush 等齐。
func (s *backgroundPool) stop() {
	s.wg.Wait()
	s.mu.Lock()
	queue := s.queue
	s.queue = nil
	s.mu.Unlock()
	for len(queue) > 0 {
		s.discard(<-queue)
	}
	s.pending.Clear()
}

func (s *backgroundPool) discard(t *background) {
	if t.p == nil {
		s.end(t.uid)
		logger.Alert("后台执行池退出，业务未执行 uid=%s", t.uid)
	}
}

func (s *backgroundPool) process(ctx context.Context) {
	defer s.wg.Done()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case t := <-s.queue:
			if ctx.Err() != nil {
				s.discard(t)
				return
			}
			s.run(t)
		}
	}
}

// post 先登记再投递，队列满时回滚登记。持有调度锁期间不等玩家锁或队列。
func (s *backgroundPool) post(t *background) bool {
	if t.p == nil {
		if err := s.begin(t.uid); err != nil {
			return false
		}
	} else if !Shutdown.Healthy() {
		return false
	}
	s.mu.Lock()
	if t.p != nil {
		if _, loaded := s.pending.LoadOrStore(t.p, t); loaded {
			s.mu.Unlock()
			return true
		}
	}
	select {
	case s.queue <- t:
		s.mu.Unlock()
		return true
	default:
		s.mu.Unlock()
		if t.p == nil {
			s.end(t.uid)
		} else {
			s.pending.CompareAndDelete(t.p, t)
		}
		return false
	}
}

func (s *backgroundPool) run(t *background) bool {
	if t.p == nil {
		defer s.end(t.uid)
	} else {
		defer s.pending.CompareAndDelete(t.p, t)
		if !Shutdown.Healthy() {
			return true
		}
	}
	err := t.execute()
	if err == nil {
		return true
	}
	if t.p != nil {
		switch err {
		case errTaskExpired:
			return true
		case ErrInboxPending:
			return false
		}
	}
	logger.Alert("玩家后台任务失败 uid=%s err=%v", t.uid, err)
	return false
}

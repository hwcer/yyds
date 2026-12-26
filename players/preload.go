package players

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hwcer/cosmo"
	"github.com/hwcer/logger"
)

type preloadPlayerDecode struct {
	Id string `bson:"_id"`
}

// loading 初始加载用户到内存
func loading() error {
	if Options.Preload == nil {
		logger.Alert("未配置预加载接口(Options.Preload)用户预加载功能未启用")
		return nil
	}

	var record int64
	tx := Options.Preload.TX().Count(&record)
	if err := tx.Err(); err != nil {
		return err
	}
	if record == 0 {
		return nil
	}
	if limit := Options.Preload.Limit(); limit > 0 && record > limit {
		record = limit
	}
	logger.Trace("开始预加载数据,累计:%d条", record)
	progress := newProgress(record)
	tx = tx.Select("_id").Limit(int(record))
	tx = tx.Range(func(cursor cosmo.Cursor) bool {
		v := &preloadPlayerDecode{}
		if e := cursor.Decode(v); e != nil {
			logger.Alert("preload error: %v", e)
			progress.Add(1)
		} else {
			progress.c <- v.Id
		}

		return true
	})
	close(progress.c)
	// Count 和 Range 的结果可能不同，始终等已派发的加载任务结束。
	progress.Wait()
	return tx.Err()
}

func newProgress(total int64) *Progress {
	r := &Progress{total: total, block: "="}
	r.c = make(chan string, 1000)
	r.wg = &sync.WaitGroup{}
	r.done = make(chan struct{})
	for i := 0; i < 10; i++ {
		r.wg.Add(1)
		go r.loading()
	}
	return r
}

type Progress struct {
	total int64
	value atomic.Int64
	block string
	done  chan struct{}
	once  sync.Once
	wg    *sync.WaitGroup
	c     chan string
}

func (this *Progress) loading() {
	defer this.wg.Done()
	for {
		select {
		case <-this.done:
			return
		case uid, ok := <-this.c:
			if ok {
				this.player(uid)
			} else {
				return
			}
		}
	}
}
func (this *Progress) player(uid string) {
	defer func() {
		if e := recover(); e != nil {
			logger.Error("玩家预加载异常 uid=%s err=%v", uid, e)
		}
		this.Add(1)
	}()
	p := NewPlayer(uid, false)
	if err := p.Loading(false); err != nil {
		logger.Alert("玩家预加载失败 uid=%s err=%v", uid, err)
		return
	}
	p.KeepAlive(0)
	manage.Store(p.Key(), p)
}

func (this *Progress) Wait() {
	// 进度条等 done 关闭后退出，不计入加载任务的 WaitGroup。
	go func() {
		t := time.NewTicker(time.Millisecond * 100)
		defer t.Stop()
		for {
			select {
			case <-this.done:
				return
			case <-t.C:
				this.Printf()
			}
		}
	}()
	this.wg.Wait()
	this.once.Do(func() { close(this.done) })
}

func (this *Progress) Add(v int64) {
	this.value.Add(v)
}

func (this *Progress) Printf() {
	s, n := this.createProgressString()
	fmt.Printf("\r[%-50s] %d%%", s, n)
	if this.value.Load() >= this.total && len(this.c) == 0 {
		fmt.Println()
		this.once.Do(func() { close(this.done) })
	}
}

func (this *Progress) createProgressString() (string, int32) {
	percent := float64(this.value.Load()) / float64(this.total)
	if percent > 1 {
		percent = 1
	}
	pn := int32(percent * 100)
	numBlocks := int(percent * 50) // 假设进度条长度为50
	var s string

	if numBlocks > 0 {
		s = strings.Repeat(this.block, numBlocks)
	}

	if n := 50 - numBlocks; n > 0 {
		s += strings.Repeat(" ", 50-numBlocks)
	}

	return s, pn
}

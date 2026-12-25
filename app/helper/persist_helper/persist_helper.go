package persist_helper

import (
	"encoding/json"
	"errors"
	"fmt"
	"gin_base/app/helper/log_helper"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultFlushInterval 默认统一周期持久化间隔
const DefaultFlushInterval = 10 * time.Second

// Task 表示一个注册到统一调度器的持久化任务
type Task struct {
	name   string
	flush  func() error
	always bool // true：每周期无条件执行；false：仅在 MarkDirty 后执行
	dirty  atomic.Bool
}

// MarkDirty 无锁标记待落盘变更（适合高频热路径调用）
func (t *Task) MarkDirty() {
	if t != nil && !t.dirty.Load() {
		t.dirty.Store(true)
	}
}

func (t *Task) flushIfNeeded() {
	if !t.always && !t.dirty.CompareAndSwap(true, false) {
		return
	}
	if err := t.flush(); err != nil {
		if !t.always {
			t.dirty.Store(true) // 失败恢复脏标记，下个周期重试
		}
		log_helper.Warning(fmt.Sprintf("💾 Persist %s failed: %v", t.name, err))
	}
}

// Flusher 统一周期性持久化调度器（单协程单定时器驱动全部落盘任务，支持优雅退出兜底刷盘）
type Flusher struct {
	interval  time.Duration
	mu        sync.RWMutex
	tasks     []*Task
	stopChan  chan struct{}
	startOnce sync.Once
	stopOnce  sync.Once
	wg        sync.WaitGroup
}

// NewFlusher 创建统一持久化调度器（interval <= 0 时默认 10 秒）
func NewFlusher(interval time.Duration) *Flusher {
	if interval <= 0 {
		interval = DefaultFlushInterval
	}
	return &Flusher{
		interval: interval,
		stopChan: make(chan struct{}),
	}
}

// Register 注册一个持久化任务，返回 Task 句柄供业务层按需 MarkDirty
func (f *Flusher) Register(name string, always bool, flush func() error) *Task {
	t := &Task{
		name:   name,
		flush:  flush,
		always: always,
	}
	f.mu.Lock()
	f.tasks = append(f.tasks, t)
	f.mu.Unlock()
	return t
}

// Start 启动单个后台定时协程，周期统一落盘所有已注册任务
func (f *Flusher) Start() {
	f.startOnce.Do(func() {
		f.wg.Add(1)
		go func() {
			defer f.wg.Done()
			ticker := time.NewTicker(f.interval)
			defer ticker.Stop()

			for {
				select {
				case <-f.stopChan:
					return
				case <-ticker.C:
					f.flushAll()
				}
			}
		}()
	})
}

// Stop 停止定时协程并对全部已注册任务执行最终兜底落盘
func (f *Flusher) Stop() {
	f.stopOnce.Do(func() {
		close(f.stopChan)
		f.wg.Wait()
		f.flushAll()
	})
}

func (f *Flusher) flushAll() {
	f.mu.RLock()
	tasks := append([]*Task(nil), f.tasks...)
	f.mu.RUnlock()
	for _, t := range tasks {
		t.flushIfNeeded()
	}
}

// LoadJSONFile 从 JSON 文件读取并反序列化（文件不存在返回 false, nil）
func LoadJSONFile(path string, dst interface{}) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return false, err
	}
	return true, nil
}

// SaveJSONFileAtomic 原子写入 JSON 文件（自动建目录 + tmp 替换，避免异常退出损坏文件）
func SaveJSONFileAtomic(path string, v interface{}) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return os.WriteFile(path, data, 0644)
	}
	return nil
}

package main

import (
	"os"
	"sync"
)

// rotFile 是日志文件（服务和面板方式下用）：超过 10MB 改名成 .1（只留一份旧的）再写新文件。
type rotFile struct {
	path string
	mu   sync.Mutex
	f    *os.File
	size int64
}

const maxLog = 10 << 20

func (w *rotFile) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f != nil && w.size+int64(len(p)) > maxLog {
		w.f.Close()
		w.f = nil
		os.Rename(w.path, w.path+".1")
	}
	if w.f == nil {
		f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return 0, err
		}
		fi, _ := f.Stat()
		w.f, w.size = f, fi.Size()
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	return n, err
}

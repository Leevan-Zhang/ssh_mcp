package logx

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type Logger struct {
	mu   sync.Mutex
	dir  string
	file *os.File
}

func New(dir string) (*Logger, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "e2e.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	return &Logger{dir: dir, file: f}, nil
}

func (l *Logger) Dir() string { return l.dir }

func (l *Logger) Log(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	line := time.Now().Local().Format("15:04:05") + " " + msg + "\n"
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Print(line)
	_, _ = l.file.WriteString(line)
}

func (l *Logger) WriteArtifact(name string, data []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_ = os.WriteFile(filepath.Join(l.dir, name), data, 0o644)
}

func (l *Logger) Close() { _ = l.file.Close() }

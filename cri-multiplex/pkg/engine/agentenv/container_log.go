package agentenv

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

const (
	defaultContainerLogDir = "/var/log/agentenv/containers"
	containerLogNotice     = "AgentENV does not expose workload logs through CRI; use the AgentENV SDK or proxy."
)

func (e *Engine) containerLogPath(record containerRecord) string {
	// 使用重算的 ID，kubelet 回收时只会匹配本容器的专用路径。
	id := agentenvContainerID(record.CRISandboxID, record.Name, record.Attempt)
	return filepath.Join(e.containerLogDir, id+".log")
}

func (e *Engine) ensureContainerLog(path string, createdAt time.Time) {
	if err := writeContainerLogNotice(path, createdAt); err != nil {
		// 日志说明写入失败时仍返回安全路径，允许 kubelet 查询状态和回收。
		log.Printf("[AgentENV] cannot write CRI log notice %s: %v", path, err)
	}
}

func writeContainerLogNotice(path string, createdAt time.Time) error {
	if file, err := os.Lstat(path); err == nil {
		if !file.Mode().IsRegular() {
			return fmt.Errorf("log path is not a regular file")
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	// CRI 日志格式为时间戳、输出流、完整行标记和正文。
	_, writeErr := fmt.Fprintf(file, "%s stderr F %s\n", createdAt.UTC().Format(time.RFC3339Nano), containerLogNotice)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

func (e *Engine) removeContainerLog(record containerRecord) {
	path := e.containerLogPath(record)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("[AgentENV] cannot remove CRI log notice %s: %v", path, err)
	}
}

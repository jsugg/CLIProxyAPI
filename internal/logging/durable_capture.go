package logging

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const captureMiB = 1024 * 1024

func (l *FileRequestLogger) SetCaptureMinFreeMB(value int64) {
	l.captureMinFreeMB.Store(value)
}

func (l *FileRequestLogger) CaptureMinFreeMB() int64 {
	return l.captureMinFreeMB.Load()
}

func (l *FileRequestLogger) CheckCaptureSpace(minimumMB int64) error {
	if err := l.ensureLogsDir(); err != nil {
		return err
	}
	return checkCaptureSpace(l.logsDir, minimumMB)
}

func checkCaptureSpace(path string, minimumMB int64) error {
	free, err := captureFreeBytes(path)
	if err != nil {
		return err
	}
	if free/captureMiB < uint64(minimumMB) {
		return fmt.Errorf("request capture disk reserve reached: %d MiB free, %d MiB required", free/captureMiB, minimumMB)
	}
	return nil
}

type durableCapture struct {
	dir          string
	lock         *os.File
	minimumMB    int64
	responseSize int64
	err          error
	interruption string
}

func (l *FileRequestLogger) StartDurableRequest(minimumMB int64, url, method string, headers map[string][]string, body []byte, requestID string, started time.Time) (*FileStreamingLogWriter, error) {
	filename := l.generateFilename(url, requestID)
	slug := strings.TrimSuffix(filename, ".log")
	filename = durableCaptureFilename(filename)

	if err := l.CheckCaptureSpace(minimumMB); err != nil {
		return nil, err
	}
	dir, lock, err := openCaptureDirectory(l.logsDir, slug)
	if err != nil {
		return nil, err
	}
	startedCapture := false
	defer func() {
		if !startedCapture {
			_ = lock.Close()
		}
	}()
	requestPath := filepath.Join(dir, "request")
	if err := writeCapturePart(requestPath, func(file *os.File) error {
		_, err := file.Write(body)
		return err
	}); err != nil {
		return nil, err
	}
	if err := writeCapturePart(filepath.Join(dir, "request-info"), func(file *os.File) error {
		return writeRequestInfoWithBody(file, url, method, headers, nil, "", started, "http", "", false)
	}); err != nil {
		return nil, err
	}
	response, err := os.OpenFile(filepath.Join(dir, "response"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(syncCaptureDirectory(dir), syncCaptureDirectory(l.logsDir)); err != nil {
		return nil, errors.Join(err, response.Close())
	}
	startedCapture = true
	return &FileStreamingLogWriter{
		logsDir:          l.logsDir,
		logFilename:      filename,
		url:              url,
		method:           method,
		timestamp:        started,
		requestHeaders:   headers,
		requestBodyPath:  requestPath,
		responseBodyPath: response.Name(),
		responseBodyFile: response,
		durable:          &durableCapture{dir: dir, lock: lock, minimumMB: minimumMB},
	}, nil
}

func (w *FileStreamingLogWriter) WriteCapturedChunk(chunk []byte) error {
	state := w.durable
	if state.err != nil || len(chunk) == 0 {
		return state.err
	}
	if err := checkCaptureSpace(w.logsDir, state.minimumMB); err != nil {
		state.err = err
		return err
	}
	n, err := w.responseBodyFile.Write(chunk)
	state.responseSize += int64(n)
	state.err = err
	return err
}

func (w *FileStreamingLogWriter) MarkCaptureInterrupted(cause string, undelivered int) {
	state := w.durable
	if state.interruption == "" {
		state.interruption = cause
	}
	if undelivered > 0 && state.err == nil {
		state.responseSize -= int64(undelivered)
		state.err = w.responseBodyFile.Truncate(state.responseSize)
		if state.err == nil {
			_, state.err = w.responseBodyFile.Seek(state.responseSize, io.SeekStart)
		}
	}
}

func (w *FileStreamingLogWriter) finishDurableCapture() (errFinish error) {
	state := w.durable
	defer func() { errFinish = errors.Join(errFinish, state.lock.Close()) }()
	err := errors.Join(state.err, w.responseBodyFile.Sync(), w.responseBodyFile.Close())
	if err != nil {
		return err
	}
	if w.logFilename == "" {
		return os.RemoveAll(state.dir)
	}
	if err := checkCaptureSpace(w.logsDir, state.minimumMB); err != nil {
		return err
	}
	if err := publishCapture(w.logsDir, state.dir, w.logFilename, w.writeFinalLog); err != nil {
		return err
	}
	return os.RemoveAll(state.dir)
}

func (l *FileRequestLogger) StartDurableWebsocket(url, method string, headers map[string][]string, requestID string, started time.Time) (*FileBodySource, error) {
	slug := strings.TrimSuffix(l.generateFilename(url, requestID), ".log")
	dir, lock, err := openCaptureDirectory(l.logsDir, slug)
	if err != nil {
		return nil, err
	}
	if err := writeCapturePart(filepath.Join(dir, "request-info"), func(file *os.File) error {
		return writeRequestInfoWithBody(file, url, method, headers, nil, "", started, "websocket", "", false)
	}); err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	if err := errors.Join(syncCaptureDirectory(dir), syncCaptureDirectory(l.logsDir)); err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	return &FileBodySource{dir: dir, captureLock: lock}, nil
}

func openCaptureDirectory(logs, slug string) (string, *os.File, error) {
	dir, err := os.MkdirTemp(logs, ".capture-"+slug+"-")
	if err != nil {
		return "", nil, err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "active"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return "", nil, err
	}
	if err := lockCaptureDirectory(lock); err != nil {
		return "", nil, errors.Join(err, lock.Close())
	}
	return dir, lock, nil
}

func writeCapturePart(path string, write func(*os.File) error) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	err = write(file)
	if err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

func durableCaptureFilename(name string) string {
	offset := strings.LastIndexByte(name, '-')
	return name[:offset] + "_0" + name[offset:]
}

// Completed captures are reclaimed by the archive, including after config reload.
func isPublishedCaptureName(name string) bool {
	if !strings.HasSuffix(name, ".log") {
		return false
	}
	end := strings.LastIndexByte(name, '-')
	if end < 0 {
		return false
	}
	stem := name[:end]
	marker := strings.LastIndex(stem, "_0")
	if marker < 7 || stem[marker-7] != 'T' {
		return false
	}
	for _, c := range stem[marker+2:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func publishCapture(logs, partial, name string, write func(*os.File) error) error {
	path := filepath.Join(partial, "complete")
	if err := writeCapturePart(path, write); err != nil {
		return err
	}
	if err := syncCaptureDirectory(partial); err != nil {
		return err
	}
	for i := 0; i <= 1000; i++ {
		candidate := name
		if i > 0 {
			offset := strings.LastIndexByte(name, '-')
			candidate = name[:offset] + strconv.Itoa(i) + name[offset:]
		}
		err := os.Link(path, filepath.Join(logs, candidate))
		if err == nil {
			return syncCaptureDirectory(logs)
		}
		if !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return fmt.Errorf("request capture filename collisions: %s", name)
}

func syncCaptureDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

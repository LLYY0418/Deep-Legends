//go:build !windows

package main

import (
	"image"
	"syscall"
	"time"
)

// R325 W3 T11：非 Windows 平台 OCR 桩与进程 CPU 时间采样（W3-contracts.md M5）。

type stubMayhemTitleOCR struct{}

func newNativeMayhemOCR() MayhemTitleOCR {
	return &stubMayhemTitleOCR{}
}

func (s *stubMayhemTitleOCR) Available() bool {
	return false
}

func (s *stubMayhemTitleOCR) RecognizeTitle(_ MayhemPixelView, _ image.Rectangle) (MayhemOCRResult, error) {
	return MayhemOCRResult{}, nil
}

func nativeMayhemProcessCPUTime() (time.Duration, bool) {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0, false
	}
	ut := time.Duration(ru.Utime.Sec)*time.Second + time.Duration(ru.Utime.Usec)*time.Microsecond
	st := time.Duration(ru.Stime.Sec)*time.Second + time.Duration(ru.Stime.Usec)*time.Microsecond
	if ut < 0 || st < 0 {
		return 0, false
	}
	return ut + st, true
}

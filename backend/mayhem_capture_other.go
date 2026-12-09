//go:build !windows

package main

// R325 W3 T11：非 Windows 平台截屏桩实现（W3-contracts.md M5）。

type stubMayhemCapturer struct{}

func newNativeMayhemCapturer() MayhemFrameCapturer {
	return &stubMayhemCapturer{}
}

func (s *stubMayhemCapturer) EngineName() string {
	return "stub"
}

func (s *stubMayhemCapturer) Capture(_ *MayhemGeometryTable) (MayhemCapturedFrame, bool, error) {
	return MayhemCapturedFrame{CaptureEngine: "stub"}, false, nil
}

func (s *stubMayhemCapturer) Close() {}

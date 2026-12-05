package core

import (
	"context"
	"testing"
	"time"

	"github.com/Bastien-Antigravity/watchdog-agent/src/supervisor"
)

func TestController_PauseAndResumeService(t *testing.T) {
	testSvc := &supervisor.Service{
		Name:         "test-svc",
		CapName:      "test_svc",
		MaxCrashes:   3,
		CrashWindow:  30 * time.Second,
		RestartDelay: 3 * time.Second,
	}
	supervisor.Services = []*supervisor.Service{testSvc}

	ctrl := NewController("127.0.0.1:5432", "127.0.0.1:8090")
	ctx := context.Background()

	status, err := ctrl.GetStatus(ctx)
	if err != nil {
		t.Fatalf("GetStatus failed: %v", err)
	}
	if len(status.Services) < 1 {
		t.Fatalf("expected at least 1 service in status")
	}
	if status.Services[0].Paused {
		t.Fatalf("expected service not paused initially")
	}

	if err := ctrl.PauseService(ctx, "test-svc"); err != nil {
		t.Fatalf("PauseService failed: %v", err)
	}
	status, _ = ctrl.GetStatus(ctx)
	if !status.Services[0].Paused {
		t.Fatalf("expected service to be paused")
	}

	testSvc.Mu.Lock()
	testSvc.InCrashLoop = true
	testSvc.CrashTimes = []time.Time{time.Now(), time.Now(), time.Now()}
	testSvc.Mu.Unlock()

	status, _ = ctrl.GetStatus(ctx)
	if !status.Services[0].InCrashLoop || status.Services[0].CrashCount != 3 {
		t.Fatalf("expected InCrashLoop=true and CrashCount=3, got %+v", status.Services[0])
	}

	if err := ctrl.ResumeService(ctx, "test-svc"); err != nil {
		t.Fatalf("ResumeService failed: %v", err)
	}
	status, _ = ctrl.GetStatus(ctx)
	if status.Services[0].Paused {
		t.Fatalf("expected service not paused after resume")
	}
	if status.Services[0].InCrashLoop || status.Services[0].CrashCount != 0 {
		t.Fatalf("expected InCrashLoop=false and CrashCount=0 after resume, got %+v", status.Services[0])
	}

	testSvc.Mu.Lock()
	testSvc.Paused = true
	testSvc.InCrashLoop = true
	testSvc.CrashTimes = []time.Time{time.Now(), time.Now(), time.Now()}
	testSvc.Mu.Unlock()

	if err := ctrl.RestartService(ctx, "test-svc"); err != nil {
		t.Fatalf("RestartService failed: %v", err)
	}
	status, _ = ctrl.GetStatus(ctx)
	if status.Services[0].Paused || status.Services[0].InCrashLoop || status.Services[0].CrashCount != 0 {
		t.Fatalf("expected RestartService to clear pause and crash-loop flags, got %+v", status.Services[0])
	}
}

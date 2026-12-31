//go:build windows

package main

import "testing"

func newDecisionTestUI() *progressUI {
	return &progressUI{
		decisionCh: make(chan bool, 1),
		cancelCh:   make(chan struct{}),
		done:       make(chan struct{}),
		phase:      phaseWelcome,
	}
}

func TestWaitStartInstallDecisionWinsOverLateCancel(t *testing.T) {
	ui := newDecisionTestUI()
	result := make(chan bool, 1)
	go func() { result <- ui.waitStart() }()
	ui.decide(true)
	ui.phase = phaseProgress
	ui.progressCancel = true
	ui.requestCancel()
	if !<-result {
		t.Fatal("install decision must win even if cancellation follows")
	}
	select {
	case <-ui.cancelCh:
	default:
		t.Fatal("progress cancellation signal should be closed")
	}
}

func TestWaitStartWelcomeCancel(t *testing.T) {
	ui := newDecisionTestUI()
	result := make(chan bool, 1)
	go func() { result <- ui.waitStart() }()
	ui.requestCancel()
	if <-result {
		t.Fatal("cancel on welcome page must not start installation")
	}
}

//go:build windows

package main

import (
	"encoding/base64"
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Minimal native progress window built directly on user32/gdi32/comctl32. No
// UI framework or cgo is involved: the window is a popup with a painted white
// header band, a STATIC status label and the built-in msctls_progress32 common
// control, pumped on its own locked OS thread while installation work
// continues on the calling goroutine.

const (
	progressWindowClass = "nfpmProgressWindow"

	wsPopup        = 0x80000000
	wsCaption      = 0x00C00000
	wsSysMenu      = 0x00080000
	wsVisible      = 0x10000000
	wsClipChildren = 0x02000000
	wsChild        = 0x40000000
	wsTabStop      = 0x00010000

	bsDefPushButton = 0x00000001
	bsAutoCheckBox  = 0x00000003

	bmGetCheck = 0x00F0
	bmSetCheck = 0x00F1
	bstChecked = 1

	swHide = 0
	swShow = 5

	wsExAppWindow = 0x00040000
	wsExTopMost   = 0x00000008

	csHRedraw = 0x0002
	csVRedraw = 0x0001

	ssLeft        = 0x0000
	ssRight       = 0x0002
	ssNoPrefix    = 0x0080
	ssEndEllipsis = 0x4000

	pbsSmooth = 0x0001

	smCxScreen = 0
	smCyScreen = 1

	colorBtnFace     = 15
	defaultGuiFont   = 17
	idcArrow         = 32512
	idiApplication   = 32512
	iccProgressClass = 0x00000020

	wmDestroy        = 0x0002
	wmPaint          = 0x000F
	wmClose          = 0x0010
	wmSetFont        = 0x0030
	wmCommand        = 0x0111
	wmTimer          = 0x0113
	wmCtlColorStatic = 0x0138
	wmApp            = 0x8000
	wmProgressUpdate = wmApp + 1
	wmProgressFinish = wmApp + 2
	wmProgressFocus  = wmApp + 3

	pbmSetPos     = 0x0402
	pbmSetRange32 = 0x0406

	dtLeft        = 0x0000
	dtVCenter     = 0x0004
	dtSingleLine  = 0x0020
	dtNoPrefix    = 0x0800
	dtEndEllipsis = 0x8000

	bkModeTransparent = 1
	diNormal          = 3

	fwBold         = 700
	defaultCharset = 1
	cleartypeQual  = 5

	headerColor   = 0x00FFFFFF
	borderColor   = 0x00D9D9D9
	titleColor    = 0x00202020
	bodyTextColor = 0x00202020
	headerHeight  = 60
	headerPadX    = 20
	headerIconSz  = 32
	headerTitleGX = 14

	windowWidth  = 420
	windowHeight = 266

	labelX        = 20
	labelY        = 72
	labelWidth    = windowWidth - 2*labelX
	labelHeight   = 20
	welcomeY      = 72
	welcomeHeight = 92
	barX          = 20
	barY          = 104
	barWidth      = windowWidth - 2*barX
	barHeight     = 20
	etaY          = 130
	etaHeight     = 18
	checkboxY     = 168
	checkboxH     = 20
	buttonWidth   = 84
	buttonHeight  = 26
	buttonY       = 198
	buttonGap     = 8
	installBtnX   = windowWidth - labelX - 2*buttonWidth - buttonGap
	cancelBtnX    = windowWidth - labelX - buttonWidth

	installBtnID = 101
	cancelBtnID  = 102
	checkboxID   = 103

	phaseWelcome    = 0
	phaseProgress   = 1
	phaseCancelling = 2

	timerID       = 1
	timerInterval = 500
)

type wndClassEx struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type initCommonControlsEx struct {
	dwSize uint32
	dwICC  uint32
}

type winPoint struct {
	x int32
	y int32
}

type winRect struct {
	left   int32
	top    int32
	right  int32
	bottom int32
}

type winMSG struct {
	hwnd     uintptr
	message  uint32
	wParam   uintptr
	lParam   uintptr
	time     uint32
	pt       winPoint
	lPrivate uint32
}

type paintStruct struct {
	hdc         uintptr
	fErase      int32
	rcPaint     winRect
	fRestore    int32
	fIncUpdate  int32
	rgbReserved [32]byte
}

// nolint: gochecknoglobals
var (
	user32DLL   = syscall.NewLazyDLL("user32.dll")
	gdi32DLL    = syscall.NewLazyDLL("gdi32.dll")
	comctl32DLL = syscall.NewLazyDLL("comctl32.dll")
	kernel32DLL = syscall.NewLazyDLL("kernel32.dll")

	procRegisterClassExW     = user32DLL.NewProc("RegisterClassExW")
	procCreateWindowExW      = user32DLL.NewProc("CreateWindowExW")
	procShowWindow           = user32DLL.NewProc("ShowWindow")
	procUpdateWindow         = user32DLL.NewProc("UpdateWindow")
	procGetMessageW          = user32DLL.NewProc("GetMessageW")
	procTranslateMessage     = user32DLL.NewProc("TranslateMessage")
	procDispatchMessageW     = user32DLL.NewProc("DispatchMessageW")
	procDefWindowProcW       = user32DLL.NewProc("DefWindowProcW")
	procDestroyWindow        = user32DLL.NewProc("DestroyWindow")
	procPostQuitMessage      = user32DLL.NewProc("PostQuitMessage")
	procPostMessageW         = user32DLL.NewProc("PostMessageW")
	procSendMessageW         = user32DLL.NewProc("SendMessageW")
	procSetWindowTextW       = user32DLL.NewProc("SetWindowTextW")
	procGetSystemMetrics     = user32DLL.NewProc("GetSystemMetrics")
	procGetSysColorBrush     = user32DLL.NewProc("GetSysColorBrush")
	procGetSysColor          = user32DLL.NewProc("GetSysColor")
	procSetTimer             = user32DLL.NewProc("SetTimer")
	procLoadCursorW          = user32DLL.NewProc("LoadCursorW")
	procLoadIconW            = user32DLL.NewProc("LoadIconW")
	procCreateIconFromRes    = user32DLL.NewProc("CreateIconFromResourceEx")
	procSetForegroundWindow  = user32DLL.NewProc("SetForegroundWindow")
	procEnableWindow         = user32DLL.NewProc("EnableWindow")
	procSetFocus             = user32DLL.NewProc("SetFocus")
	procBeginPaint           = user32DLL.NewProc("BeginPaint")
	procEndPaint             = user32DLL.NewProc("EndPaint")
	procGetClientRect        = user32DLL.NewProc("GetClientRect")
	procFillRect             = user32DLL.NewProc("FillRect")
	procDrawTextW            = user32DLL.NewProc("DrawTextW")
	procDrawIconEx           = user32DLL.NewProc("DrawIconEx")
	procSetBkMode            = gdi32DLL.NewProc("SetBkMode")
	procSetTextColor         = gdi32DLL.NewProc("SetTextColor")
	procCreateSolidBrush     = gdi32DLL.NewProc("CreateSolidBrush")
	procCreateFontW          = gdi32DLL.NewProc("CreateFontW")
	procGetStockObject       = gdi32DLL.NewProc("GetStockObject")
	procSetBkColor           = gdi32DLL.NewProc("SetBkColor")
	procSelectObject         = gdi32DLL.NewProc("SelectObject")
	procDeleteObject         = gdi32DLL.NewProc("DeleteObject")
	procInitCommonControlsEx = comctl32DLL.NewProc("InitCommonControlsEx")
	procGetModuleHandleW     = kernel32DLL.NewProc("GetModuleHandleW")
	wndProcCallback          = syscall.NewCallback(progressWndProc)
	activeProgressUI         *progressUI
)

type progressUI struct {
	title           string
	welcome         string
	actionLabel     string
	checkboxText    string
	checkboxChecked bool
	progressCancel  bool
	removeConfig    bool
	started         time.Time
	ready           chan struct{}
	done            chan struct{}

	decisionCh chan bool
	cancelCh   chan struct{}

	mu     sync.Mutex
	label  string
	doneN  int
	total  int
	posted bool

	phase int // accessed on the UI thread only

	hwnd           uintptr
	labelHwnd      uintptr
	barHwnd        uintptr
	etaHwnd        uintptr
	welcomeHwnd    uintptr
	checkboxHwnd   uintptr
	installBtnHwnd uintptr
	cancelBtnHwnd  uintptr
	hInstance      uintptr
	icon           uintptr
	headerFont     uintptr

	decisionOnce sync.Once
	cancelOnce   sync.Once
	closeOnce    sync.Once
	startErr     error
}

// startProgress creates and shows the installer window on its starting page.
// progressCancel controls whether the Cancel button stays available once the
// progress page is shown. Window startup failures are returned so interactive
// installs never continue without a UI.
func startProgress(title, welcome, actionLabel, checkboxText string, checkboxChecked, progressCancel bool) (*progressUI, error) {
	if actionLabel == "" {
		actionLabel = "Install"
	}
	ui := &progressUI{
		title:           title,
		welcome:         welcome,
		actionLabel:     actionLabel,
		checkboxText:    checkboxText,
		checkboxChecked: checkboxChecked,
		progressCancel:  progressCancel,
		started:         time.Now(),
		label:           "Preparing...",
		ready:           make(chan struct{}),
		done:            make(chan struct{}),
		decisionCh:      make(chan bool, 1),
		cancelCh:        make(chan struct{}),
		phase:           phaseWelcome,
	}
	go ui.run()
	<-ui.ready
	if ui.hwnd == 0 {
		<-ui.done
		return nil, ui.startErr
	}
	return ui, nil
}

// waitStart blocks until the user clicks the primary action button or cancels
// the starting page.
func (ui *progressUI) waitStart() bool {
	if ui == nil {
		return true
	}
	select {
	case started := <-ui.decisionCh:
		return started
	case <-ui.done:
		return false
	}
}

// decide records the first start-page decision; later decisions are ignored.
func (ui *progressUI) decide(started bool) {
	if ui == nil {
		return
	}
	ui.decisionOnce.Do(func() {
		ui.decisionCh <- started
	})
}

// removeConfigRequested reports whether the configuration-removal checkbox
// was checked when the user confirmed the uninstall.
func (ui *progressUI) removeConfigRequested() bool {
	if ui == nil {
		return false
	}
	return ui.removeConfig
}

// isCancelled reports whether the user has requested cancellation.
func (ui *progressUI) isCancelled() bool {
	if ui == nil {
		return false
	}
	select {
	case <-ui.cancelCh:
		return true
	default:
		return false
	}
}

func (ui *progressUI) cancelSignal() <-chan struct{} {
	if ui == nil {
		return nil
	}
	return ui.cancelCh
}

func showControl(hwnd uintptr, visible bool) {
	if hwnd == 0 {
		return
	}
	if visible {
		procShowWindow.Call(hwnd, swShow)
		return
	}
	procShowWindow.Call(hwnd, swHide)
}

func (ui *progressUI) showWelcomeControls() {
	showControl(ui.welcomeHwnd, true)
	showControl(ui.checkboxHwnd, ui.checkboxHwnd != 0)
	showControl(ui.installBtnHwnd, true)
	showControl(ui.cancelBtnHwnd, true)
	showControl(ui.labelHwnd, false)
	showControl(ui.barHwnd, false)
	showControl(ui.etaHwnd, false)
}

func (ui *progressUI) showProgressControls() {
	showControl(ui.welcomeHwnd, false)
	showControl(ui.checkboxHwnd, false)
	showControl(ui.installBtnHwnd, false)
	showControl(ui.labelHwnd, true)
	showControl(ui.barHwnd, true)
	showControl(ui.etaHwnd, true)
	showControl(ui.cancelBtnHwnd, ui.progressCancel)
}

// requestCancel handles the Cancel button and window close attempts. Must run
// on the UI thread.
func (ui *progressUI) requestCancel() {
	switch ui.phase {
	case phaseWelcome:
		ui.decide(false)
	case phaseProgress:
		if !ui.progressCancel {
			return
		}
		ui.phase = phaseCancelling
		ui.cancelOnce.Do(func() { close(ui.cancelCh) })
		if ui.cancelBtnHwnd != 0 {
			procEnableWindow.Call(ui.cancelBtnHwnd, 0)
		}
		ui.mu.Lock()
		ui.label = "Cancelling..."
		ui.mu.Unlock()
		ui.applyUpdate()
	}
}

// set updates the status text and progress position. It is safe to call from
// any goroutine and on a nil receiver.
func (ui *progressUI) set(label string, done, total int) {
	if ui == nil {
		return
	}
	if total > 0 && done > total {
		done = total
	}
	ui.mu.Lock()
	ui.label = label
	ui.doneN = done
	ui.total = total
	post := !ui.posted
	if post {
		ui.posted = true
	}
	ui.mu.Unlock()
	if post && ui.hwnd != 0 {
		procPostMessageW.Call(ui.hwnd, wmProgressUpdate, 0, 0)
	}
}

// focus asks the UI thread to bring the progress window back to the
// foreground, e.g. after a script console has been spawned.
func (ui *progressUI) focus() {
	if ui == nil || ui.hwnd == 0 {
		return
	}
	procPostMessageW.Call(ui.hwnd, wmProgressFocus, 0, 0)
}

// close destroys the window and returns once the UI thread has exited.
func (ui *progressUI) close() {
	if ui == nil {
		return
	}
	ui.closeOnce.Do(func() {
		procPostMessageW.Call(ui.hwnd, wmProgressFinish, 0, 0)
	})
	select {
	case <-ui.done:
	case <-time.After(2 * time.Second):
	}
}

func (ui *progressUI) run() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(ui.done)

	if err := ui.createWindow(); err != nil {
		ui.hwnd = 0
		ui.startErr = err
		close(ui.ready)
		return
	}
	activeProgressUI = ui
	ui.applyUpdate()
	procShowWindow.Call(ui.hwnd, swShowNormal)
	procUpdateWindow.Call(ui.hwnd)
	procSetForegroundWindow.Call(ui.hwnd)
	if ui.installBtnHwnd != 0 {
		procSetFocus.Call(ui.installBtnHwnd)
	}
	close(ui.ready)

	ui.messageLoop()
	activeProgressUI = nil
}

func (ui *progressUI) messageLoop() {
	var msg winMSG
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(r) <= 0 {
			return
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

func (ui *progressUI) createWindow() error {
	hInstance, _, _ := procGetModuleHandleW.Call(0)
	ui.hInstance = hInstance
	className, err := syscall.UTF16PtrFromString(progressWindowClass)
	if err != nil {
		return err
	}
	title := ui.title
	if title == "" {
		title = "nfpm installer"
	}
	titlePtr, err := syscall.UTF16PtrFromString(title)
	if err != nil {
		return err
	}
	icon, _, _ := procLoadIconW.Call(hInstance, 1)
	if icon == 0 {
		icon = loadNFPMIcon()
	}
	if icon == 0 {
		icon, _, _ = procLoadIconW.Call(0, idiApplication)
	}
	ui.icon = icon
	cursor, _, _ := procLoadCursorW.Call(0, idcArrow)
	wc := wndClassEx{
		cbSize:        uint32(unsafe.Sizeof(wndClassEx{})),
		style:         csHRedraw | csVRedraw,
		lpfnWndProc:   wndProcCallback,
		hInstance:     hInstance,
		hIcon:         icon,
		hCursor:       cursor,
		hbrBackground: colorBtnFace + 1,
		lpszClassName: className,
		hIconSm:       icon,
	}
	if r, _, callErr := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		return fmt.Errorf("registering progress window class: %w", callErr)
	}
	if face, err := syscall.UTF16PtrFromString("Segoe UI"); err == nil {
		fontHeight := int64(-16)
		font, _, _ := procCreateFontW.Call(
			uintptr(fontHeight), 0, 0, 0,
			fwBold, 0, 0, 0,
			defaultCharset, 0, 0, cleartypeQual, 0,
			uintptr(unsafe.Pointer(face)),
		)
		ui.headerFont = font
	}

	screenW, _, _ := procGetSystemMetrics.Call(smCxScreen)
	screenH, _, _ := procGetSystemMetrics.Call(smCyScreen)
	x := (int(screenW) - windowWidth) / 2
	y := (int(screenH) - windowHeight) / 2
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	hwnd, _, callErr := procCreateWindowExW.Call(
		uintptr(wsExAppWindow|wsExTopMost),
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(titlePtr)),
		uintptr(wsPopup|wsCaption|wsSysMenu|wsVisible|wsClipChildren),
		uintptr(x), uintptr(y), windowWidth, windowHeight,
		0, 0, hInstance, 0,
	)
	if hwnd == 0 {
		return fmt.Errorf("creating progress window: %w", callErr)
	}
	ui.hwnd = hwnd

	font, _, _ := procGetStockObject.Call(defaultGuiFont)
	staticClass, _ := syscall.UTF16PtrFromString("STATIC")
	welcomePtr, _ := syscall.UTF16PtrFromString(ui.welcome)
	welcomeHwnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(staticClass)),
		uintptr(unsafe.Pointer(welcomePtr)),
		uintptr(wsChild|ssLeft|ssNoPrefix),
		labelX, welcomeY, labelWidth, welcomeHeight,
		hwnd, 0, hInstance, 0,
	)
	if welcomeHwnd != 0 {
		procSendMessageW.Call(welcomeHwnd, wmSetFont, font, 1)
	}
	ui.welcomeHwnd = welcomeHwnd

	labelPtr, _ := syscall.UTF16PtrFromString(ui.label)
	labelHwnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(staticClass)),
		uintptr(unsafe.Pointer(labelPtr)),
		uintptr(wsChild|ssLeft|ssNoPrefix|ssEndEllipsis),
		labelX, labelY, labelWidth, labelHeight,
		hwnd, 0, hInstance, 0,
	)
	if labelHwnd != 0 {
		procSendMessageW.Call(labelHwnd, wmSetFont, font, 1)
	}
	ui.labelHwnd = labelHwnd

	etaPtr, _ := syscall.UTF16PtrFromString("")
	etaHwnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(staticClass)),
		uintptr(unsafe.Pointer(etaPtr)),
		uintptr(wsChild|ssRight|ssNoPrefix|ssEndEllipsis),
		labelX, etaY, labelWidth, etaHeight,
		hwnd, 0, hInstance, 0,
	)
	if etaHwnd != 0 {
		procSendMessageW.Call(etaHwnd, wmSetFont, font, 1)
	}
	ui.etaHwnd = etaHwnd

	icc := initCommonControlsEx{
		dwSize: uint32(unsafe.Sizeof(initCommonControlsEx{})),
		dwICC:  iccProgressClass,
	}
	procInitCommonControlsEx.Call(uintptr(unsafe.Pointer(&icc)))
	progressClass, _ := syscall.UTF16PtrFromString("msctls_progress32")
	barHwnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(progressClass)),
		0,
		uintptr(wsChild|pbsSmooth),
		barX, barY, barWidth, barHeight,
		hwnd, 0, hInstance, 0,
	)
	ui.barHwnd = barHwnd

	buttonClass, _ := syscall.UTF16PtrFromString("BUTTON")
	if ui.checkboxText != "" {
		checkboxPtr, _ := syscall.UTF16PtrFromString(ui.checkboxText)
		checkboxHwnd, _, _ := procCreateWindowExW.Call(
			0,
			uintptr(unsafe.Pointer(buttonClass)),
			uintptr(unsafe.Pointer(checkboxPtr)),
			uintptr(wsChild|wsTabStop|bsAutoCheckBox),
			labelX, checkboxY, labelWidth, checkboxH,
			hwnd, checkboxID, hInstance, 0,
		)
		if checkboxHwnd != 0 {
			procSendMessageW.Call(checkboxHwnd, wmSetFont, font, 1)
			if ui.checkboxChecked {
				procSendMessageW.Call(checkboxHwnd, bmSetCheck, bstChecked, 0)
			}
		}
		ui.checkboxHwnd = checkboxHwnd
	}
	installText, _ := syscall.UTF16PtrFromString(ui.actionLabel)
	installHwnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(buttonClass)),
		uintptr(unsafe.Pointer(installText)),
		uintptr(wsChild|wsTabStop|bsDefPushButton),
		installBtnX, buttonY, buttonWidth, buttonHeight,
		hwnd, installBtnID, hInstance, 0,
	)
	if installHwnd != 0 {
		procSendMessageW.Call(installHwnd, wmSetFont, font, 1)
	}
	ui.installBtnHwnd = installHwnd
	cancelText, _ := syscall.UTF16PtrFromString("Cancel")
	cancelHwnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(buttonClass)),
		uintptr(unsafe.Pointer(cancelText)),
		uintptr(wsChild|wsTabStop),
		cancelBtnX, buttonY, buttonWidth, buttonHeight,
		hwnd, cancelBtnID, hInstance, 0,
	)
	if cancelHwnd != 0 {
		procSendMessageW.Call(cancelHwnd, wmSetFont, font, 1)
	}
	ui.cancelBtnHwnd = cancelHwnd
	ui.showWelcomeControls()
	procSetTimer.Call(hwnd, timerID, timerInterval, 0)
	return nil
}

// loadNFPMIcon builds a 32x32 HICON from the embedded nfpm favicon image.
func loadNFPMIcon() uintptr {
	raw, err := base64.StdEncoding.DecodeString(nfpmIconBase64)
	if err != nil || len(raw) == 0 {
		return 0
	}
	icon, _, _ := procCreateIconFromRes.Call(
		uintptr(unsafe.Pointer(&raw[0])), uintptr(len(raw)),
		1, 0x00030000, headerIconSz, headerIconSz, 0,
	)
	runtime.KeepAlive(raw)
	return icon
}

// applyUpdate must run on the UI thread.
func (ui *progressUI) applyUpdate() {
	ui.mu.Lock()
	label, done, total := ui.label, ui.doneN, ui.total
	ui.mu.Unlock()
	if ui.labelHwnd != 0 {
		if ptr, err := syscall.UTF16PtrFromString(label); err == nil {
			procSetWindowTextW.Call(ui.labelHwnd, uintptr(unsafe.Pointer(ptr)))
		}
	}
	if ui.etaHwnd != 0 {
		if ptr, err := syscall.UTF16PtrFromString(progressETA(done, total, time.Since(ui.started))); err == nil {
			procSetWindowTextW.Call(ui.etaHwnd, uintptr(unsafe.Pointer(ptr)))
		}
	}
	if ui.barHwnd == 0 {
		return
	}
	if total <= 0 {
		procSendMessageW.Call(ui.barHwnd, pbmSetRange32, 0, 1)
		procSendMessageW.Call(ui.barHwnd, pbmSetPos, 0, 0)
		return
	}
	procSendMessageW.Call(ui.barHwnd, pbmSetRange32, 0, uintptr(total))
	procSendMessageW.Call(ui.barHwnd, pbmSetPos, uintptr(done), 0)
}

// progressETA renders the percent and a rough remaining-time estimate from the
// average rate observed so far.
func progressETA(done, total int, elapsed time.Duration) string {
	if total <= 0 {
		return ""
	}
	if done > total {
		done = total
	}
	if done < 0 {
		done = 0
	}
	pct := done * 100 / total
	if pct >= 100 {
		return "100%"
	}
	if done == 0 {
		return fmt.Sprintf("%d%%", pct)
	}
	if elapsed < 0 {
		elapsed = 0
	}
	remaining := elapsed * time.Duration(total-done) / time.Duration(done)
	seconds := int(remaining / time.Second)
	if remaining%time.Second != 0 {
		seconds++
	}
	if seconds < 1 {
		return fmt.Sprintf("%d%% - less than a second remaining", pct)
	}
	if seconds == 1 {
		return fmt.Sprintf("%d%% - about 1 second remaining", pct)
	}
	return fmt.Sprintf("%d%% - about %d seconds remaining", pct, seconds)
}

// paintHeader draws the white title band that mimics the NSIS modern UI
// header. Must run on the UI thread.
func (ui *progressUI) paintHeader(hwnd uintptr) uintptr {
	var ps paintStruct
	hdc, _, _ := procBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
	if hdc == 0 {
		return 0
	}
	var rc winRect
	procGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&rc)))

	header := winRect{left: 0, top: 0, right: rc.right, bottom: headerHeight}
	brush, _, _ := procCreateSolidBrush.Call(headerColor)
	procFillRect.Call(hdc, uintptr(unsafe.Pointer(&header)), brush)
	procDeleteObject.Call(brush)
	line := winRect{left: 0, top: headerHeight - 1, right: rc.right, bottom: headerHeight}
	if border, _, _ := procCreateSolidBrush.Call(borderColor); border != 0 {
		procFillRect.Call(hdc, uintptr(unsafe.Pointer(&line)), border)
		procDeleteObject.Call(border)
	}

	textLeft := int32(headerPadX)
	if ui.icon != 0 {
		procDrawIconEx.Call(
			hdc, headerPadX, (headerHeight-headerIconSz)/2, ui.icon,
			headerIconSz, headerIconSz, 0, 0, diNormal,
		)
		textLeft = headerPadX + headerIconSz + headerTitleGX
	}
	oldFont := uintptr(0)
	if ui.headerFont != 0 {
		oldFont, _, _ = procSelectObject.Call(hdc, ui.headerFont)
	}
	oldBk, _, _ := procSetBkMode.Call(hdc, bkModeTransparent)
	procSetTextColor.Call(hdc, titleColor)
	if titlePtr, err := syscall.UTF16PtrFromString(ui.title); err == nil && titlePtr != nil {
		tr := winRect{left: textLeft, top: 0, right: rc.right - headerPadX, bottom: headerHeight}
		procDrawTextW.Call(
			hdc, uintptr(unsafe.Pointer(titlePtr)), ^uintptr(0),
			uintptr(unsafe.Pointer(&tr)),
			dtLeft|dtVCenter|dtSingleLine|dtNoPrefix|dtEndEllipsis,
		)
	}
	procSetBkMode.Call(hdc, oldBk)
	if oldFont != 0 {
		procSelectObject.Call(hdc, oldFont)
	}
	procEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
	return 0
}

func progressWndProc(hwnd, msg, wparam, lparam uintptr) uintptr {
	switch msg {
	case wmClose:
		if ui := activeProgressUI; ui != nil {
			ui.requestCancel()
		}
		return 0
	case wmCommand:
		ui := activeProgressUI
		if ui == nil {
			return 0
		}
		switch int(wparam & 0xffff) {
		case installBtnID:
			if ui.phase == phaseWelcome {
				if ui.checkboxHwnd != 0 {
					r, _, _ := procSendMessageW.Call(ui.checkboxHwnd, bmGetCheck, 0, 0)
					ui.removeConfig = r == bstChecked
				}
				ui.phase = phaseProgress
				ui.started = time.Now()
				ui.mu.Lock()
				ui.label = "Preparing..."
				ui.doneN = 0
				ui.total = 0
				ui.mu.Unlock()
				ui.showProgressControls()
				ui.decide(true)
				ui.applyUpdate()
			}
		case cancelBtnID:
			ui.requestCancel()
		}
		return 0
	case wmPaint:
		if ui := activeProgressUI; ui != nil {
			return ui.paintHeader(hwnd)
		}
	case wmProgressUpdate:
		if ui := activeProgressUI; ui != nil {
			ui.mu.Lock()
			ui.posted = false
			ui.mu.Unlock()
			ui.applyUpdate()
		}
		return 0
	case wmTimer:
		if ui := activeProgressUI; ui != nil {
			ui.applyUpdate()
		}
		return 0
	case wmProgressFocus:
		procSetForegroundWindow.Call(hwnd)
		return 0
	case wmProgressFinish:
		procDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	case wmCtlColorStatic:
		if wparam != 0 {
			procSetBkMode.Call(wparam, bkModeTransparent)
			color, _, _ := procGetSysColor.Call(colorBtnFace)
			procSetBkColor.Call(wparam, color)
			procSetTextColor.Call(wparam, bodyTextColor)
		}
		brush, _, _ := procGetSysColorBrush.Call(colorBtnFace)
		return brush
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wparam, lparam)
	return r
}

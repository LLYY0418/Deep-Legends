package spellinput

import (
	"context"
	"time"
)

// 仅读取的三个虚拟键码（与 Win32 VK_* 常量一致）。
const (
	VKLeftButton  = 0x01 // VK_LBUTTON
	VKRightButton = 0x02 // VK_RBUTTON
	VKTab         = 0x09 // VK_TAB
)

// 轮询节奏常量：没按 Tab 每 30ms 只看 Tab；按住 Tab 每 8ms 看鼠标。
const (
	IdlePollInterval   = 30 * time.Millisecond
	ActivePollInterval = 8 * time.Millisecond
)

// Event 表示轮询状态机产出的原始按键/点击事件。
type Event struct {
	Kind     string // "tab" | "click" | "closed"
	Down     bool
	Button   string // "left" | "right"
	X, Y     int
	ClickQPC int64
	TabQPC   int64
}

// PollDeps 抽象按键读取、光标、前台/存活判断、QPC 时钟与高精度可等待定时器，便于跨平台离线测试。
type PollDeps interface {
	KeyState(vk int) uint16
	CursorPos() (x, y int, ok bool)
	ButtonsSwapped() bool
	IsGameForeground() bool
	IsGameWindowAlive() bool
	QPC() (now int64, freq int64)
	Wait(ctx context.Context, d time.Duration) error
}

// RunPoller 运行 Tab 与鼠标左右键轮询状态机，直到 ctx 取消或游戏窗口消失：
// - 只在游戏窗口是前台时有效；失去前台按 Tab 松开处理；
// - 没按 Tab 时每 30ms 只看 Tab，不读鼠标；
// - 刚按下 Tab 时先读一次鼠标左右键清掉旧的低位，再每 8ms 轮询鼠标；
// - 鼠标按下判定用 state & 0x8001（低位抓两次轮询之间的短点击）；
// - 系统交换左右键（SM_SWAPBUTTON）时把物理键换回逻辑左右键；
// - 无固定时长上限，对局超过 30 分钟仍持续运行。
func RunPoller(ctx context.Context, deps PollDeps, emit func(Event)) error {
	if deps == nil || emit == nil {
		return nil
	}

	tab_down := false
	var tab_qpc int64
	phys_left_held := false
	phys_right_held := false

	release_tab := func() {
		if !tab_down {
			return
		}
		now_qpc, _ := deps.QPC()
		tab_down = false
		phys_left_held = false
		phys_right_held = false
		emit(Event{
			Kind:   "tab",
			Down:   false,
			TabQPC: now_qpc,
		})
	}

	for {
		if ctx.Err() != nil {
			release_tab()
			return ctx.Err()
		}
		if !deps.IsGameWindowAlive() {
			release_tab()
			return nil
		}

		if !deps.IsGameForeground() {
			release_tab()
			if err := deps.Wait(ctx, IdlePollInterval); err != nil {
				return err
			}
			continue
		}

		tab_state := deps.KeyState(VKTab)
		is_tab_now_down := (tab_state & 0x8000) != 0

		if !tab_down {
			if is_tab_now_down {
				tab_qpc, _ = deps.QPC()
				tab_down = true
				// 刚按下 Tab 时先读一次鼠标左右键，清掉此前积累的旧低位（0x0001），
				// 并记录当前是否已按住鼠标，避免按住鼠标再按 Tab 误触发点击。
				phys_left_held = (deps.KeyState(VKLeftButton) & 0x8000) != 0
				phys_right_held = (deps.KeyState(VKRightButton) & 0x8000) != 0
				emit(Event{
					Kind:   "tab",
					Down:   true,
					TabQPC: tab_qpc,
				})
				if err := deps.Wait(ctx, ActivePollInterval); err != nil {
					release_tab()
					return err
				}
				continue
			}
			if err := deps.Wait(ctx, IdlePollInterval); err != nil {
				return err
			}
			continue
		}

		// Tab 正在按住状态。
		if !is_tab_now_down {
			release_tab()
			if err := deps.Wait(ctx, IdlePollInterval); err != nil {
				return err
			}
			continue
		}

		// 按住 Tab 时检查物理左键与右键，使用 state & 0x8001 捕获短点击。
		swapped := deps.ButtonsSwapped()
		left_state := deps.KeyState(VKLeftButton)
		right_state := deps.KeyState(VKRightButton)

		var left_clicked, right_clicked bool
		left_clicked, phys_left_held = detectClickEdge(left_state, phys_left_held)
		right_clicked, phys_right_held = detectClickEdge(right_state, phys_right_held)

		if left_clicked || right_clicked {
			click_qpc, _ := deps.QPC()
			x, y, ok := deps.CursorPos()
			if ok {
				if left_clicked {
					emit(Event{
						Kind:     "click",
						Button:   logicalButton(true, swapped),
						X:        x,
						Y:        y,
						ClickQPC: click_qpc,
						TabQPC:   tab_qpc,
					})
				}
				if right_clicked {
					emit(Event{
						Kind:     "click",
						Button:   logicalButton(false, swapped),
						X:        x,
						Y:        y,
						ClickQPC: click_qpc,
						TabQPC:   tab_qpc,
					})
				}
			}
		}

		if err := deps.Wait(ctx, ActivePollInterval); err != nil {
			release_tab()
			return err
		}
	}
}

// detectClickEdge 根据 GetAsyncKeyState 返回值与上一次按住状态判定是否发生新点击。
// - 上一次未按住且本次 (state & 0x8001) != 0 → 触发点击（含两次轮询之间的短点击）；
// - 上一次已按住时仅在松开（高位为 0）后重置 held，避免按住期间重复触发。
func detectClickEdge(state uint16, prev_held bool) (clicked bool, next_held bool) {
	currently_down := (state & 0x8000) != 0
	if !prev_held {
		if (state & 0x8001) != 0 {
			return true, currently_down
		}
		return false, false
	}
	return false, currently_down
}

// logicalButton 根据系统是否交换左右键（SM_SWAPBUTTON）将物理鼠标按键映射为逻辑左右键。
func logicalButton(is_physical_left bool, swapped bool) string {
	if is_physical_left {
		if swapped {
			return "right"
		}
		return "left"
	}
	if swapped {
		return "left"
	}
	return "right"
}

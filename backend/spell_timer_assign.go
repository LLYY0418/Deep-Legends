package main

import (
	"image"
	"math"
)

const (
	spellTimerAssignMargin  = 0.20 // 最优方案要比次优方案高出这么多才采信
	spellTimerAssignRowMin  = 0.60 // 点击时要改某一行，这一行的头像至少要有这个分（低于它多半被鼠标或提示框挡住）
	spellTimerAssignIconPad = 3.0  // 技能图标比对时四周放宽的像素
)

// spellTimerRowScores 是整块面板的比对结果：face[行][敌人]、icon[行][敌人]。
// 没有头像模板的敌人，face 列全为 0：每个方案都恰好用到他一次，不影响方案之间的比较。
type spellTimerRowScores struct {
	face, icon [5][]float64
}

func scoreSpellTimerRows(im MayhemPixelView, p spellTimerPanel, left bool, enemies []spellTimerEnemy) (t spellTimerRowScores) {
	cands := make([][]float32, len(enemies))
	for i := range enemies {
		cands[i] = enemies[i].face
	}
	n := int(math.Round(spellTimerIconSize * p.s))
	tpl := map[*MayhemPixelView]*spellTimerTemplate{}
	for _, e := range enemies {
		for _, ic := range e.icons {
			if ic != nil && tpl[ic] == nil {
				k := &spellTimerTemplate{n, n, resizeSpellTimer(*ic, ic.Bounds, n, spellTimerLuma)}
				k.normalize()
				tpl[ic] = k
			}
		}
	}
	for r := range t.face {
		t.face[r] = spellTimerFaceScores(im, p, left, r, cands)
		t.icon[r] = make([]float64, len(enemies))
		for e := range enemies {
			if cands[e] == nil {
				t.face[r][e] = 0
			}
		}
		for q := 0; q < 2; q++ {
			x, y := spellTimerIconXY(p, left, r, q)
			box := image.Rect(int(x-spellTimerAssignIconPad), int(y-spellTimerAssignIconPad), int(x+spellTimerAssignIconPad)+n+1, int(y+spellTimerAssignIconPad)+n+1)
			if !box.In(im.Bounds) {
				continue
			}
			pl := newSpellTimerPlane(im, box, spellTimerLuma, 1)
			got := map[*MayhemPixelView]float64{}
			for e, en := range enemies {
				ic := en.icons[q]
				if ic == nil {
					continue
				}
				v, ok := got[ic]
				if !ok {
					v, _, _ = matchSpellTimer(pl, tpl[ic])
					got[ic] = v
				}
				t.icon[r][e] += v / 2
			}
		}
	}
	return
}

// assignSpellTimerRowsJoint 把所有行一起分配，而不是逐行各认各的：
// 枚举全部「敌人 → 行」方案（最多 120 种），总分 = Σ(头像分 + 技能图标分)，取总分最高的方案。
// 与最优方案差距不足 spellTimerAssignMargin 的其他方案里，凡是位置有分歧的敌人都算没认出来（-1）。
func assignSpellTimerRowsJoint(t spellTimerRowScores, enemies int) (rows [5]int, sure int) {
	for i := range rows {
		rows[i] = -1
	}
	if enemies < 1 || enemies > 5 {
		return
	}
	type plan struct {
		sum float64
		at  [5]int // at[敌人] = 行
	}
	var plans []plan
	var cur plan
	var used [5]bool
	var walk func(e int)
	walk = func(e int) {
		if e == enemies {
			plans = append(plans, cur)
			return
		}
		for r := 0; r < 5; r++ {
			if used[r] {
				continue
			}
			v := t.face[r][e] + t.icon[r][e]
			used[r], cur.at[e] = true, r
			cur.sum += v
			walk(e + 1)
			cur.sum -= v
			used[r] = false
		}
	}
	walk(0)
	best := 0
	for i := range plans {
		if plans[i].sum > plans[best].sum {
			best = i
		}
	}
	for e := 0; e < enemies; e++ {
		clear := true
		for i := range plans {
			if plans[best].sum-plans[i].sum < spellTimerAssignMargin && plans[i].at[e] != plans[best].at[e] {
				clear = false
				break
			}
		}
		if clear {
			rows[plans[best].at[e]] = e
			sure++
		}
	}
	return
}

// updateSpellTimerRowsOnClick 点击时重新核对行顺序（玩家可以拖动换行）。
// 只有全部敌人都认清、且每个要改的行头像都没被挡住时才换；否则原样返回。绝不只改被点的那一行。
func updateSpellTimerRowsOnClick(cur [5]int, t spellTimerRowScores, enemies int) ([5]int, bool) {
	next, sure := assignSpellTimerRowsJoint(t, enemies)
	if sure != enemies || next == cur {
		return cur, false
	}
	for r := range next {
		if next[r] == cur[r] {
			continue
		}
		if next[r] >= 0 && t.face[r][next[r]] < spellTimerAssignRowMin {
			return cur, false
		}
	}
	return next, true
}

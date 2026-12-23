package main

import (
	"fmt"
	"os"
	"testing"
)

// 2026-12-23 真机录屏：加里奥、内瑟斯、墨菲特、卢锡安、萨勒芬妮（从上到下）。
// unseen-01：对面还没进视野，头像变暗并带问号；seen-01：已进视野。录屏放大到 2880 宽。
var spellTimerAssignIDs = []int{3, 75, 54, 236, 147}
var spellTimerAssignSpells = [][2]string{{"Flash", "Teleport"}, {"Flash", "Haste"}, {"Flash", "Teleport"}, {"Barrier", "Flash"}, {"Flash", "Heal"}}

func spellTimerAssignFixture(t testing.TB, name string) (MayhemPixelView, spellTimerPanel, []spellTimerEnemy) {
	t.Helper()
	read := func(p string) *MayhemPixelView {
		b, err := os.ReadFile("testdata/spell-timer/" + p)
		if err != nil {
			t.Fatal(err)
		}
		v, err := decodeSpellTimerIconView(b)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	icons := map[string]*MayhemPixelView{}
	for _, k := range []string{"Flash", "Teleport", "Haste", "Barrier", "Heal"} {
		icons[k] = read("spell-Summoner" + k + ".png")
	}
	var es []spellTimerEnemy
	for i, id := range spellTimerAssignIDs {
		b, ok := bundledChampionIcon(fmt.Sprintf("/lol-game-data/assets/v1/champion-icons/%d.png", id))
		if !ok {
			t.Fatalf("missing champion %d", id)
		}
		f, err := buildSpellTimerFaceTemplate(b)
		if err != nil {
			t.Fatal(err)
		}
		es = append(es, spellTimerEnemy{f, [2]*MayhemPixelView{icons[spellTimerAssignSpells[i][0]], icons[spellTimerAssignSpells[i][1]]}})
	}
	v := *read(name)
	_, p := findSpellTimerPanelWide(v, v.Bounds, []float64{1.252})
	return v, p, es
}

func TestSpellTimerJointAssign(t *testing.T) {
	want := [5]int{0, 1, 2, 3, 4}
	for _, name := range []string{"unseen-01.png", "seen-01.png"} {
		v, p, es := spellTimerAssignFixture(t, name)
		for miss := -1; miss < 5; miss++ { // miss：这个敌人的头像模板没加载成功
			in := append([]spellTimerEnemy(nil), es...)
			if miss >= 0 {
				in[miss].face = nil
			}
			sc := scoreSpellTimerRows(v, p, false, in)
			if rows, sure := assignSpellTimerRowsJoint(sc, 5); rows != want || sure != 5 {
				t.Errorf("%s 缺 %d：%v 认出 %d", name, miss, rows, sure)
			}
			if got, changed := updateSpellTimerRowsOnClick(want, sc, 5); changed || got != want {
				t.Errorf("%s 缺 %d：没换行却改了映射 %v", name, miss, got)
			}
			// 玩家真的拖动换过行时要能纠正回来
			if got, changed := updateSpellTimerRowsOnClick([5]int{0, 1, 4, 3, 2}, sc, 5); miss < 0 && (!changed || got != want) {
				t.Errorf("%s：换行后没有纠正 %v", name, got)
			}
		}
	}
}

// 旧的逐行规则在这张图上会把最后一行（萨勒芬妮，模板缺失）认成墨菲特，浮层因此在两行之间跳。
func TestSpellTimerOldRowRuleReproducesJump(t *testing.T) {
	v, p, es := spellTimerAssignFixture(t, "unseen-01.png")
	es[4].face = nil
	sc := scoreSpellTimerRows(v, p, false, es)
	if f := sc.face[4]; f[2] < spellTimerFaceMin || f[2]-f[4] < spellTimerFaceLead {
		t.Fatalf("夹具不再复现：墨菲特 %.2f 萨勒芬妮 %.2f", f[2], f[4])
	}
}

func TestSpellTimerJointAssignAmbiguous(t *testing.T) {
	// 两个敌人都缺模板且技能相同：分不清就都不认，其余三个照常
	v, p, es := spellTimerAssignFixture(t, "seen-01.png")
	es[0].face, es[2].face = nil, nil
	rows, sure := assignSpellTimerRowsJoint(scoreSpellTimerRows(v, p, false, es), 5)
	if rows != [5]int{-1, 1, -1, 3, 4} || sure != 3 {
		t.Fatalf("%v %d", rows, sure)
	}
}

func BenchmarkSpellTimerJointAssign(b *testing.B) {
	v, p, es := spellTimerAssignFixture(b, "seen-01.png")
	for b.Loop() {
		assignSpellTimerRowsJoint(scoreSpellTimerRows(v, p, false, es), 5)
	}
}

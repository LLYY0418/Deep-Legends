package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// draftCoachMinCounterGames 低于该对位样本量时不给克制高分，避免小样本噪声误导选人。
	draftCoachMinCounterGames = 25
	// draftCoachCounterPriorWeight 贝叶斯样本收缩先验权重：counterDelta = (winRate - 50) * n / (n + 80)。
	draftCoachCounterPriorWeight = 80.0
	// draftCoachSynergyPriorWeight 队友 2v2 协同贝叶斯先验权重。
	draftCoachSynergyPriorWeight = 120.0
	// draftCoachMasteryCap 本人熟练度加分封顶值，保证不能把被严重克制的英雄强顶第 1。
	draftCoachMasteryCap = 12.0
	// draftCoachSevereCounterDelta 触发熟练度限幅的严重被克制阈值。
	draftCoachSevereCounterDelta = -2.5
	// draftCoachTopLimit 选人推荐默认输出前 5 位英雄。
	draftCoachTopLimit = 5

	// 针对装与鞋子标准装备 ID（与 Data Dragon / 客户端装备库一致）。
	itemPlatedSteelcaps     int64 = 3047 // 铁板靴
	itemMercurysTreads      int64 = 3111 // 水银之靴
	itemExecutionersCalling int64 = 3123 // 死刑宣告（AD 重伤）
	itemOblivionOrb         int64 = 3916 // 湮灭宝珠（AP 重伤）
	itemBrambleVest         int64 = 3076 // 荆棘背心（坦克重伤）
	itemLiandrysTorment     int64 = 6653 // 兰德里的折磨（AP 打肉）
	itemVoidStaff           int64 = 3135 // 虚空之杖（AP 法穿）
	itemLordDominiksRegards int64 = 3036 // 多米尼克领主的致意（AD 穿甲打肉）
	itemBladeOfRuinedKing   int64 = 3153 // 破败王者之刃（AD 百分比打肉）
	itemZhonyasHourglass    int64 = 3157 // 中娅沙漏（AP 保命）
	itemSteraksGage         int64 = 3053 // 斯特拉克的挑战护手（战士保命）
	itemHexdrinker          int64 = 3155 // 饮魔刀（AD 防法伤爆发）
	itemGuardianAngel       int64 = 3026 // 守护天使（ADC 保命）
)

// championCombatProfile 描述单个英雄的三维伤害构成（三者之和恒为 100）与核心机制标签。
type championCombatProfile struct {
	PhysicalPct int  // 物理伤害占比（0-100）
	MagicPct    int  // 法术伤害占比（0-100）
	TruePct     int  // 真实伤害占比（0-100）
	Tank        bool // 前排坦克 / 重装承伤
	Engage      bool // 强开团
	Dive        bool // 突进 / 切入刺客战士
	Poke        bool // 远程消耗
	AntiDive    bool // 防突反手控制 / 保护
	TankBuster  bool // 百分比 / 真伤打肉
	HighHeal    bool // 强回复 / 吸血 / 治疗
	HardCC      bool // 具备稳定硬控（用于水银靴对抗判定）
}

// championCombatProfiles 覆盖 bundledChampionNames() 全部 173 个正数英雄的伤害构成与机制标签。
var championCombatProfiles = map[int64]championCombatProfile{
	1:   {PhysicalPct: 8, MagicPct: 90, TruePct: 2, Engage: true, AntiDive: true, HardCC: true},                                // 黑暗之女 安妮
	2:   {PhysicalPct: 72, MagicPct: 0, TruePct: 28, Dive: true, HighHeal: true},                                               // 狂战士 奥拉夫
	3:   {PhysicalPct: 6, MagicPct: 92, TruePct: 2, Tank: true, Engage: true, AntiDive: true, HardCC: true},                    // 正义巨像 加里奥
	4:   {PhysicalPct: 16, MagicPct: 82, TruePct: 2, Poke: true, HardCC: true},                                                 // 卡牌大师 崔斯特
	5:   {PhysicalPct: 86, MagicPct: 12, TruePct: 2, Engage: true, Dive: true, HardCC: true},                                   // 德邦总管 赵信
	6:   {PhysicalPct: 84, MagicPct: 2, TruePct: 14, Tank: true, TankBuster: true, HardCC: true},                               // 无畏战车 厄加特
	7:   {PhysicalPct: 10, MagicPct: 88, TruePct: 2, Dive: true, Poke: true, HardCC: true},                                     // 诡术妖姬 乐芙兰
	8:   {PhysicalPct: 5, MagicPct: 93, TruePct: 2, HighHeal: true},                                                            // 猩红收割者 弗拉基米尔
	9:   {PhysicalPct: 4, MagicPct: 94, TruePct: 2, Engage: true, HighHeal: true, HardCC: true},                                // 远古恐惧 费德提克
	10:  {PhysicalPct: 36, MagicPct: 62, TruePct: 2, TankBuster: true},                                                         // 正义天使 凯尔
	11:  {PhysicalPct: 68, MagicPct: 2, TruePct: 30, Dive: true, TankBuster: true},                                             // 无极剑圣 易
	12:  {PhysicalPct: 12, MagicPct: 86, TruePct: 2, Tank: true, Engage: true, AntiDive: true, HardCC: true},                   // 牛头酋长 阿利斯塔
	13:  {PhysicalPct: 5, MagicPct: 93, TruePct: 2, TankBuster: true, HardCC: true},                                            // 符文法师 瑞兹
	14:  {PhysicalPct: 70, MagicPct: 28, TruePct: 2, Tank: true, Engage: true, HardCC: true},                                   // 亡灵战神 赛恩
	15:  {PhysicalPct: 96, MagicPct: 2, TruePct: 2, Poke: true},                                                                // 战争女神 希维尔
	16:  {PhysicalPct: 8, MagicPct: 90, TruePct: 2, HighHeal: true, AntiDive: true},                                            // 众星之子 索拉卡
	17:  {PhysicalPct: 20, MagicPct: 78, TruePct: 2, Poke: true},                                                               // 迅捷斥候 提莫
	18:  {PhysicalPct: 86, MagicPct: 12, TruePct: 2, Dive: true},                                                               // 麦林炮手 崔丝塔娜
	19:  {PhysicalPct: 46, MagicPct: 52, TruePct: 2, Dive: true, HighHeal: true, HardCC: true},                                 // 祖安怒兽 沃里克
	20:  {PhysicalPct: 10, MagicPct: 84, TruePct: 6, Tank: true, Engage: true, HighHeal: true, HardCC: true},                   // 雪原双子 努努和威朗普
	21:  {PhysicalPct: 88, MagicPct: 10, TruePct: 2, Poke: true},                                                               // 赏金猎人 厄运小姐
	22:  {PhysicalPct: 86, MagicPct: 12, TruePct: 2, Engage: true, Poke: true, HardCC: true},                                   // 寒冰射手 艾希
	23:  {PhysicalPct: 96, MagicPct: 2, TruePct: 2, Dive: true, HighHeal: true},                                                // 蛮族之王 泰达米尔
	24:  {PhysicalPct: 68, MagicPct: 30, TruePct: 2, Dive: true, HardCC: true},                                                 // 武器大师 贾克斯
	25:  {PhysicalPct: 5, MagicPct: 93, TruePct: 2, AntiDive: true, HardCC: true},                                              // 堕落天使 莫甘娜
	26:  {PhysicalPct: 6, MagicPct: 92, TruePct: 2, AntiDive: true, HardCC: true},                                              // 时光守护者 基兰
	27:  {PhysicalPct: 6, MagicPct: 92, TruePct: 2, Tank: true, AntiDive: true, HardCC: true},                                  // 炼金术士 辛吉德
	28:  {PhysicalPct: 4, MagicPct: 94, TruePct: 2, Dive: true, HardCC: true},                                                  // 痛苦之拥 伊芙琳
	29:  {PhysicalPct: 78, MagicPct: 10, TruePct: 12},                                                                          // 瘟疫之源 图奇
	30:  {PhysicalPct: 3, MagicPct: 95, TruePct: 2, Poke: true},                                                                // 死亡颂唱者 卡尔萨斯
	31:  {PhysicalPct: 14, MagicPct: 64, TruePct: 22, Tank: true, HardCC: true},                                                // 虚空恐惧 科加斯
	32:  {PhysicalPct: 10, MagicPct: 82, TruePct: 8, Tank: true, Engage: true, HardCC: true},                                   // 殇之木乃伊 阿木木
	33:  {PhysicalPct: 24, MagicPct: 74, TruePct: 2, Tank: true, Engage: true, HardCC: true},                                   // 披甲龙龟 拉莫斯
	34:  {PhysicalPct: 4, MagicPct: 94, TruePct: 2, AntiDive: true, HardCC: true},                                              // 冰晶凤凰 艾尼维亚
	35:  {PhysicalPct: 60, MagicPct: 36, TruePct: 4, Dive: true, AntiDive: true, HardCC: true},                                 // 恶魔小丑 萨科
	36:  {PhysicalPct: 58, MagicPct: 40, TruePct: 2, Tank: true, HighHeal: true},                                               // 祖安狂人 蒙多医生
	37:  {PhysicalPct: 8, MagicPct: 90, TruePct: 2, HighHeal: true, HardCC: true},                                              // 琴瑟仙女 娑娜
	38:  {PhysicalPct: 6, MagicPct: 92, TruePct: 2, Dive: true},                                                                // 虚空行者 卡萨丁
	39:  {PhysicalPct: 68, MagicPct: 30, TruePct: 2, Dive: true, HighHeal: true, HardCC: true},                                 // 刀锋舞者 艾瑞莉娅
	40:  {PhysicalPct: 8, MagicPct: 90, TruePct: 2, AntiDive: true, HighHeal: true, HardCC: true},                              // 风暴之怒 迦娜
	41:  {PhysicalPct: 72, MagicPct: 10, TruePct: 18, Poke: true, TankBuster: true},                                            // 海洋之灾 普朗克
	42:  {PhysicalPct: 80, MagicPct: 10, TruePct: 10, Poke: true},                                                              // 英勇投弹手 库奇
	43:  {PhysicalPct: 6, MagicPct: 92, TruePct: 2, Poke: true, HardCC: true},                                                  // 天启者 卡尔玛
	44:  {PhysicalPct: 32, MagicPct: 66, TruePct: 2, Tank: true, AntiDive: true, HighHeal: true, HardCC: true},                 // 瓦洛兰之盾 塔里克
	45:  {PhysicalPct: 4, MagicPct: 94, TruePct: 2, AntiDive: true, HardCC: true},                                              // 邪恶小法师 维迦
	48:  {PhysicalPct: 82, MagicPct: 16, TruePct: 2, TankBuster: true, HighHeal: true},                                         // 巨魔之王 特朗德尔
	50:  {PhysicalPct: 6, MagicPct: 92, TruePct: 2, Tank: true, HighHeal: true, HardCC: true},                                  // 诺克萨斯统领 斯维因
	51:  {PhysicalPct: 94, MagicPct: 4, TruePct: 2, Poke: true, HardCC: true},                                                  // 皮城女警 凯特琳
	53:  {PhysicalPct: 18, MagicPct: 80, TruePct: 2, Tank: true, Engage: true, HardCC: true},                                   // 蒸汽机器人 布里茨
	54:  {PhysicalPct: 18, MagicPct: 80, TruePct: 2, Tank: true, Engage: true, HardCC: true},                                   // 熔岩巨兽 墨菲特
	55:  {PhysicalPct: 18, MagicPct: 80, TruePct: 2, Dive: true},                                                               // 不祥之刃 卡特琳娜
	56:  {PhysicalPct: 92, MagicPct: 6, TruePct: 2, Engage: true, Dive: true, HardCC: true},                                    // 永恒梦魇 魔腾
	57:  {PhysicalPct: 12, MagicPct: 86, TruePct: 2, Tank: true, Engage: true, AntiDive: true, HighHeal: true, HardCC: true},   // 扭曲树精 茂凯
	58:  {PhysicalPct: 86, MagicPct: 12, TruePct: 2, Dive: true, HighHeal: true, HardCC: true},                                 // 荒漠屠夫 雷克顿
	59:  {PhysicalPct: 86, MagicPct: 12, TruePct: 2, Engage: true, Dive: true, HardCC: true},                                   // 德玛西亚皇子 嘉文四世
	60:  {PhysicalPct: 12, MagicPct: 86, TruePct: 2, Dive: true, HardCC: true},                                                 // 蜘蛛女皇 伊莉丝
	61:  {PhysicalPct: 6, MagicPct: 92, TruePct: 2, Poke: true, HardCC: true},                                                  // 发条魔灵 奥莉安娜
	62:  {PhysicalPct: 88, MagicPct: 10, TruePct: 2, Engage: true, Dive: true, HardCC: true},                                   // 齐天大圣 孙悟空
	63:  {PhysicalPct: 4, MagicPct: 94, TruePct: 2, Poke: true, TankBuster: true, HardCC: true},                                // 复仇焰魂 布兰德
	64:  {PhysicalPct: 84, MagicPct: 14, TruePct: 2, Engage: true, Dive: true, HardCC: true},                                   // 盲僧 李青
	67:  {PhysicalPct: 68, MagicPct: 2, TruePct: 30, TankBuster: true, HardCC: true},                                           // 暗夜猎手 薇恩
	68:  {PhysicalPct: 8, MagicPct: 90, TruePct: 2, Poke: true, TankBuster: true},                                              // 机械公敌 兰博
	69:  {PhysicalPct: 4, MagicPct: 94, TruePct: 2, AntiDive: true, TankBuster: true, HighHeal: true, HardCC: true},            // 魔蛇之拥 卡西奥佩娅
	72:  {PhysicalPct: 60, MagicPct: 38, TruePct: 2, Tank: true, Engage: true, HardCC: true},                                   // 上古领主 斯卡纳
	74:  {PhysicalPct: 6, MagicPct: 92, TruePct: 2, Poke: true, AntiDive: true, TankBuster: true, HardCC: true},                // 大发明家 黑默丁格
	75:  {PhysicalPct: 74, MagicPct: 24, TruePct: 2, Tank: true, HighHeal: true},                                               // 沙漠死神 内瑟斯
	76:  {PhysicalPct: 14, MagicPct: 84, TruePct: 2, Poke: true, Dive: true, HighHeal: true},                                   // 狂野女猎手 奈德丽
	77:  {PhysicalPct: 28, MagicPct: 70, TruePct: 2, Tank: true, TankBuster: true, HighHeal: true, HardCC: true},               // 兽灵行者 乌迪尔
	78:  {PhysicalPct: 84, MagicPct: 14, TruePct: 2, Tank: true, Engage: true, AntiDive: true, HardCC: true},                   // 圣锤之毅 波比
	79:  {PhysicalPct: 8, MagicPct: 90, TruePct: 2, Engage: true, AntiDive: true, HighHeal: true, HardCC: true},                // 酒桶 古拉加斯
	80:  {PhysicalPct: 92, MagicPct: 6, TruePct: 2, Engage: true, Dive: true, HardCC: true},                                    // 不屈之枪 潘森
	81:  {PhysicalPct: 76, MagicPct: 22, TruePct: 2, Poke: true},                                                               // 探险家 伊泽瑞尔
	82:  {PhysicalPct: 14, MagicPct: 84, TruePct: 2, Tank: true, TankBuster: true},                                             // 铁铠冥魂 莫德凯撒
	83:  {PhysicalPct: 76, MagicPct: 22, TruePct: 2, TankBuster: true, HighHeal: true},                                         // 牧魂人 约里克
	84:  {PhysicalPct: 16, MagicPct: 82, TruePct: 2, Dive: true},                                                               // 离群之刺 阿卡丽
	85:  {PhysicalPct: 14, MagicPct: 84, TruePct: 2, Engage: true, Poke: true, HardCC: true},                                   // 狂暴之心 凯南
	86:  {PhysicalPct: 74, MagicPct: 2, TruePct: 24, Tank: true, Dive: true},                                                   // 德玛西亚之力 盖伦
	89:  {PhysicalPct: 20, MagicPct: 78, TruePct: 2, Tank: true, Engage: true, HardCC: true},                                   // 曙光女神 蕾欧娜
	90:  {PhysicalPct: 4, MagicPct: 94, TruePct: 2, AntiDive: true, TankBuster: true, HardCC: true},                            // 虚空先知 玛尔扎哈
	91:  {PhysicalPct: 96, MagicPct: 2, TruePct: 2, Dive: true},                                                                // 刀锋之影 泰隆
	92:  {PhysicalPct: 96, MagicPct: 2, TruePct: 2, Dive: true, HardCC: true},                                                  // 放逐之刃 锐雯
	96:  {PhysicalPct: 40, MagicPct: 56, TruePct: 4, Poke: true, TankBuster: true},                                             // 深渊巨口 克格莫
	98:  {PhysicalPct: 38, MagicPct: 60, TruePct: 2, Tank: true, AntiDive: true, HardCC: true},                                 // 暮光之眼 慎
	99:  {PhysicalPct: 5, MagicPct: 93, TruePct: 2, Poke: true, HardCC: true},                                                  // 光辉女郎 拉克丝
	101: {PhysicalPct: 4, MagicPct: 94, TruePct: 2, Poke: true, HardCC: true},                                                  // 远古巫灵 泽拉斯
	102: {PhysicalPct: 34, MagicPct: 64, TruePct: 2, Dive: true, Poke: true},                                                   // 龙血武姬 希瓦娜
	103: {PhysicalPct: 8, MagicPct: 74, TruePct: 18, Poke: true, HardCC: true},                                                 // 九尾妖狐 阿狸
	104: {PhysicalPct: 94, MagicPct: 4, TruePct: 2},                                                                            // 法外狂徒 格雷福斯
	105: {PhysicalPct: 10, MagicPct: 88, TruePct: 2, Dive: true, HardCC: true},                                                 // 潮汐海灵 菲兹
	106: {PhysicalPct: 54, MagicPct: 44, TruePct: 2, Tank: true, Engage: true, Dive: true, HighHeal: true, HardCC: true},       // 不灭狂雷 沃利贝尔
	107: {PhysicalPct: 88, MagicPct: 10, TruePct: 2, Dive: true, HighHeal: true, HardCC: true},                                 // 傲之追猎者 雷恩加尔
	110: {PhysicalPct: 68, MagicPct: 30, TruePct: 2, Poke: true, TankBuster: true, HardCC: true},                               // 惩戒之箭 韦鲁斯
	111: {PhysicalPct: 20, MagicPct: 78, TruePct: 2, Tank: true, Engage: true, AntiDive: true, HardCC: true},                   // 深海泰坦 诺提勒斯
	112: {PhysicalPct: 5, MagicPct: 93, TruePct: 2, Poke: true, HardCC: true},                                                  // 奥术先驱 维克托
	113: {PhysicalPct: 34, MagicPct: 64, TruePct: 2, Tank: true, Engage: true, HardCC: true},                                   // 北地之怒 瑟庄妮
	114: {PhysicalPct: 62, MagicPct: 2, TruePct: 36, Dive: true, TankBuster: true, HighHeal: true},                             // 无双剑姬 菲奥娜
	115: {PhysicalPct: 4, MagicPct: 94, TruePct: 2, Poke: true},                                                                // 爆破鬼才 吉格斯
	117: {PhysicalPct: 10, MagicPct: 88, TruePct: 2, AntiDive: true, HardCC: true},                                             // 仙灵女巫 璐璐
	119: {PhysicalPct: 96, MagicPct: 2, TruePct: 2},                                                                            // 荣耀行刑官 德莱文
	120: {PhysicalPct: 84, MagicPct: 14, TruePct: 2, Engage: true, Dive: true, HighHeal: true, HardCC: true},                   // 战争之影 赫卡里姆
	121: {PhysicalPct: 94, MagicPct: 4, TruePct: 2, Dive: true},                                                                // 虚空掠夺者 卡兹克
	122: {PhysicalPct: 76, MagicPct: 0, TruePct: 24, TankBuster: true, HighHeal: true, HardCC: true},                           // 诺克萨斯之手 德莱厄斯
	126: {PhysicalPct: 86, MagicPct: 12, TruePct: 2, Poke: true},                                                               // 未来守护者 杰斯
	127: {PhysicalPct: 6, MagicPct: 92, TruePct: 2, Engage: true, AntiDive: true, HardCC: true},                                // 冰霜女巫 丽桑卓
	131: {PhysicalPct: 12, MagicPct: 86, TruePct: 2, Engage: true, Dive: true, HardCC: true},                                   // 皎月女神 黛安娜
	133: {PhysicalPct: 96, MagicPct: 2, TruePct: 2},                                                                            // 德玛西亚之翼 奎因
	134: {PhysicalPct: 4, MagicPct: 86, TruePct: 10, Poke: true, AntiDive: true, HardCC: true},                                 // 暗黑元首 辛德拉
	136: {PhysicalPct: 4, MagicPct: 92, TruePct: 4, TankBuster: true, HardCC: true},                                            // 铸星龙王 奥瑞利安·索尔
	141: {PhysicalPct: 92, MagicPct: 6, TruePct: 2, Dive: true, TankBuster: true, HighHeal: true, HardCC: true},                // 影流之镰 凯隐
	142: {PhysicalPct: 6, MagicPct: 82, TruePct: 12, Poke: true, HardCC: true},                                                 // 暮光星灵 佐伊
	143: {PhysicalPct: 6, MagicPct: 92, TruePct: 2, Poke: true, AntiDive: true, HardCC: true},                                  // 荆棘之兴 婕拉
	145: {PhysicalPct: 64, MagicPct: 34, TruePct: 2, Dive: true, TankBuster: true},                                             // 虚空之女 卡莎
	147: {PhysicalPct: 6, MagicPct: 92, TruePct: 2, Poke: true, HighHeal: true, HardCC: true},                                  // 星籁歌姬 萨勒芬妮
	150: {PhysicalPct: 84, MagicPct: 14, TruePct: 2, Tank: true, Engage: true, HardCC: true},                                   // 迷失之牙 纳尔
	154: {PhysicalPct: 10, MagicPct: 88, TruePct: 2, Tank: true, Engage: true, HighHeal: true, HardCC: true},                   // 生化魔人 扎克
	157: {PhysicalPct: 90, MagicPct: 8, TruePct: 2, Dive: true, HardCC: true},                                                  // 疾风剑豪 亚索
	161: {PhysicalPct: 4, MagicPct: 70, TruePct: 26, Poke: true, TankBuster: true, HardCC: true},                               // 虚空之眼 维克兹
	163: {PhysicalPct: 5, MagicPct: 93, TruePct: 2, Poke: true, AntiDive: true, HardCC: true},                                  // 岩雀 塔莉垭
	164: {PhysicalPct: 64, MagicPct: 4, TruePct: 32, Engage: true, Dive: true, TankBuster: true, HardCC: true},                 // 青钢影 卡蜜尔
	166: {PhysicalPct: 88, MagicPct: 10, TruePct: 2, Dive: true},                                                               // 影哨 阿克尚
	200: {PhysicalPct: 72, MagicPct: 8, TruePct: 20, Dive: true, TankBuster: true, HardCC: true},                               // 虚空女皇 卑尔维斯
	201: {PhysicalPct: 22, MagicPct: 76, TruePct: 2, Tank: true, AntiDive: true, HardCC: true},                                 // 弗雷尔卓德之心 布隆
	202: {PhysicalPct: 92, MagicPct: 6, TruePct: 2, Poke: true, HardCC: true},                                                  // 戏命师 烬
	203: {PhysicalPct: 86, MagicPct: 12, TruePct: 2, TankBuster: true},                                                         // 永猎双子 千珏
	221: {PhysicalPct: 76, MagicPct: 22, TruePct: 2},                                                                           // 祖安花火 泽丽
	222: {PhysicalPct: 94, MagicPct: 4, TruePct: 2, HardCC: true},                                                              // 暴走萝莉 金克丝
	223: {PhysicalPct: 20, MagicPct: 78, TruePct: 2, Tank: true, AntiDive: true, HighHeal: true, HardCC: true},                 // 河流之王 塔姆
	233: {PhysicalPct: 90, MagicPct: 6, TruePct: 4, Dive: true, HighHeal: true, HardCC: true},                                  // 狂厄蔷薇 贝蕾亚
	234: {PhysicalPct: 86, MagicPct: 12, TruePct: 2, Dive: true, TankBuster: true, HighHeal: true, HardCC: true},               // 破败之王 佛耶戈
	235: {PhysicalPct: 92, MagicPct: 6, TruePct: 2, Poke: true, HighHeal: true, HardCC: true},                                  // 涤魂圣枪 赛娜
	236: {PhysicalPct: 90, MagicPct: 8, TruePct: 2},                                                                            // 圣枪游侠 卢锡安
	238: {PhysicalPct: 92, MagicPct: 6, TruePct: 2, Dive: true, Poke: true},                                                    // 影流之主 劫
	240: {PhysicalPct: 94, MagicPct: 4, TruePct: 2, Engage: true, Dive: true},                                                  // 暴怒骑士 克烈
	245: {PhysicalPct: 12, MagicPct: 86, TruePct: 2, Dive: true, HardCC: true},                                                 // 时间刺客 艾克
	246: {PhysicalPct: 94, MagicPct: 4, TruePct: 2, Dive: true, HardCC: true},                                                  // 元素女皇 奇亚娜
	254: {PhysicalPct: 94, MagicPct: 4, TruePct: 2, Engage: true, Dive: true, HardCC: true},                                    // 皮城执法官 蔚
	266: {PhysicalPct: 88, MagicPct: 10, TruePct: 2, Dive: true, HighHeal: true, HardCC: true},                                 // 暗裔剑魔 亚托克斯
	267: {PhysicalPct: 8, MagicPct: 90, TruePct: 2, AntiDive: true, HighHeal: true, HardCC: true},                              // 唤潮鲛姬 娜美
	268: {PhysicalPct: 6, MagicPct: 92, TruePct: 2, Poke: true, AntiDive: true, TankBuster: true, HardCC: true},                // 沙漠皇帝 阿兹尔
	350: {PhysicalPct: 6, MagicPct: 92, TruePct: 2, HighHeal: true},                                                            // 魔法猫咪 悠米
	360: {PhysicalPct: 92, MagicPct: 6, TruePct: 2, Dive: true, HighHeal: true},                                                // 沙漠玫瑰 莎弥拉
	412: {PhysicalPct: 22, MagicPct: 76, TruePct: 2, Tank: true, Engage: true, AntiDive: true, HardCC: true},                   // 魂锁典狱长 锤石
	420: {PhysicalPct: 92, MagicPct: 6, TruePct: 2, AntiDive: true, HighHeal: true},                                            // 海兽祭司 俄洛伊
	421: {PhysicalPct: 82, MagicPct: 4, TruePct: 14, Dive: true, HardCC: true},                                                 // 虚空遁地兽 雷克塞
	427: {PhysicalPct: 12, MagicPct: 86, TruePct: 2, AntiDive: true, HardCC: true},                                             // 翠神 艾翁
	429: {PhysicalPct: 92, MagicPct: 6, TruePct: 2},                                                                            // 复仇之矛 卡莉丝塔
	432: {PhysicalPct: 14, MagicPct: 84, TruePct: 2, Engage: true, AntiDive: true, HardCC: true},                               // 星界游神 巴德
	497: {PhysicalPct: 14, MagicPct: 84, TruePct: 2, Engage: true, AntiDive: true, HardCC: true},                               // 幻翎 洛
	498: {PhysicalPct: 94, MagicPct: 4, TruePct: 2, AntiDive: true, HardCC: true},                                              // 逆羽 霞
	516: {PhysicalPct: 36, MagicPct: 62, TruePct: 2, Tank: true, Engage: true, HardCC: true},                                   // 山隐之焰 奥恩
	517: {PhysicalPct: 8, MagicPct: 90, TruePct: 2, Dive: true, HighHeal: true, HardCC: true},                                  // 解脱者 塞拉斯
	518: {PhysicalPct: 10, MagicPct: 88, TruePct: 2, Engage: true, HardCC: true},                                               // 万花通灵 妮蔻
	523: {PhysicalPct: 90, MagicPct: 8, TruePct: 2, HardCC: true},                                                              // 残月之肃 厄斐琉斯
	526: {PhysicalPct: 20, MagicPct: 78, TruePct: 2, Tank: true, Engage: true, HardCC: true},                                   // 镕铁少女 芮尔
	555: {PhysicalPct: 74, MagicPct: 2, TruePct: 24, Engage: true, Dive: true, HardCC: true},                                   // 血港鬼影 派克
	711: {PhysicalPct: 6, MagicPct: 92, TruePct: 2, Engage: true, AntiDive: true, HardCC: true},                                // 愁云使者 薇古丝
	777: {PhysicalPct: 70, MagicPct: 22, TruePct: 8, Engage: true, Dive: true, TankBuster: true, HighHeal: true, HardCC: true}, // 封魔剑魂 永恩
	799: {PhysicalPct: 92, MagicPct: 6, TruePct: 2, Dive: true, TankBuster: true, HardCC: true},                                // 铁血狼母 安蓓萨
	800: {PhysicalPct: 8, MagicPct: 88, TruePct: 4, Poke: true, AntiDive: true, HardCC: true},                                  // 流光镜影 梅尔
	804: {PhysicalPct: 78, MagicPct: 20, TruePct: 2},                                                                           // 不破之誓 芸阿娜
	805: {PhysicalPct: 15, MagicPct: 80, TruePct: 5, Dive: true},                                                               // 灰烬驱魔人 洛克
	875: {PhysicalPct: 72, MagicPct: 2, TruePct: 26, Tank: true, Engage: true, TankBuster: true, HardCC: true},                 // 腕豪 瑟提
	876: {PhysicalPct: 6, MagicPct: 78, TruePct: 16, Engage: true, TankBuster: true, HighHeal: true, HardCC: true},             // 含羞蓓蕾 莉莉娅
	887: {PhysicalPct: 12, MagicPct: 62, TruePct: 26, Dive: true, TankBuster: true, HighHeal: true},                            // 灵罗娃娃 格温
	888: {PhysicalPct: 10, MagicPct: 88, TruePct: 2, AntiDive: true, HardCC: true},                                             // 炼金男爵 烈娜塔
	893: {PhysicalPct: 6, MagicPct: 92, TruePct: 2, Dive: true, Poke: true},                                                    // 双界灵兔 阿萝拉
	895: {PhysicalPct: 92, MagicPct: 6, TruePct: 2, Dive: true, TankBuster: true, HighHeal: true},                              // 不羁之悦 尼菈
	897: {PhysicalPct: 74, MagicPct: 6, TruePct: 20, Tank: true, Engage: true, AntiDive: true, HardCC: true},                   // 纳祖芒荣耀 奎桑提
	901: {PhysicalPct: 58, MagicPct: 24, TruePct: 18, Poke: true, TankBuster: true},                                            // 炽炎雏龙 斯莫德
	902: {PhysicalPct: 8, MagicPct: 90, TruePct: 2, AntiDive: true, HighHeal: true},                                            // 明烛 米利欧
	904: {PhysicalPct: 85, MagicPct: 10, TruePct: 5, Dive: true, HighHeal: true, HardCC: true},                                 // 不落魔锋 亚恒
	910: {PhysicalPct: 4, MagicPct: 94, TruePct: 2, Poke: true, HardCC: true},                                                  // 异画师 彗
	950: {PhysicalPct: 96, MagicPct: 2, TruePct: 2, Dive: true},                                                                // 百裂冥犬 纳亚菲利
}

// championCombatProfileFor 返回指定英雄的伤害与机制画像；未收录英雄返回均衡兜底值避免除零。
func championCombatProfileFor(championID int64) (championCombatProfile, bool) {
	if prof, ok := championCombatProfiles[championID]; ok {
		return prof, true
	}
	return championCombatProfile{PhysicalPct: 50, MagicPct: 50, TruePct: 0}, false
}

// draftDamageSplit 表示阵容物理/法术/真实伤害三色比例（有人时三者之和恒为 100）。
type draftDamageSplit struct {
	Physical int `json:"physical"`
	Magic    int `json:"magic"`
	True     int `json:"true"`
}

// draftTeamSideSummary 描述单侧（我方或敌方）阵容的伤害分布与特征标签。
type draftTeamSideSummary struct {
	ChampionCount int              `json:"championCount"`
	Damage        draftDamageSplit `json:"damage"`
	Tags          []string         `json:"tags"`
	TankCount     int              `json:"tankCount"`
	EngageCount   int              `json:"engageCount"`
	DiveCount     int              `json:"diveCount"`
	PokeCount     int              `json:"pokeCount"`
	AntiDiveCount int              `json:"antiDiveCount"`
	HighHealCount int              `json:"highHealCount"`
	hardCCCount   int
}

// draftTeamAnalysis 表示双方 5v5 阵容横评及针对性应对短签。
type draftTeamAnalysis struct {
	Ally        draftTeamSideSummary `json:"ally"`
	Enemy       draftTeamSideSummary `json:"enemy"`
	CounterTips []string             `json:"counterTips"`
}

// analyzeTeamComp 对我方与敌方已见英雄执行 5v5 伤害构成与机制横评，输出简洁标签与应对建议。
func analyzeTeamComp(allyIDs, enemyIDs []int64) draftTeamAnalysis {
	ally := summarizeTeamSide(allyIDs)
	enemy := summarizeTeamSide(enemyIDs)
	tips := make([]string, 0, 5)
	if enemy.ChampionCount > 0 {
		if enemy.Damage.Physical >= 78 {
			tips = append(tips, "宜护甲鞋")
		}
		if enemy.Damage.Magic >= 65 && enemy.hardCCCount >= 2 {
			tips = append(tips, "宜水银靴")
		}
		if enemy.HighHealCount >= 2 {
			tips = append(tips, "早做重伤")
		}
		if enemy.TankCount >= 2 {
			tips = append(tips, "宜做穿透/百分比")
		}
		if enemy.DiveCount >= 2 {
			tips = append(tips, "留反手控")
		}
	}
	return draftTeamAnalysis{
		Ally:        ally,
		Enemy:       enemy,
		CounterTips: tips,
	}
}

// summarizeTeamSide 汇总单侧阵容的平均三维伤害比例与机制标签。
func summarizeTeamSide(rawIDs []int64) draftTeamSideSummary {
	ids := dedupePositiveIDs(rawIDs)
	summary := draftTeamSideSummary{
		Tags: []string{},
	}
	if len(ids) == 0 {
		return summary
	}
	var sumPhys, sumMagic, sumTrue int
	for _, id := range ids {
		prof, _ := championCombatProfileFor(id)
		sumPhys += prof.PhysicalPct
		sumMagic += prof.MagicPct
		sumTrue += prof.TruePct
		if prof.Tank {
			summary.TankCount++
		}
		if prof.Engage {
			summary.EngageCount++
		}
		if prof.Dive {
			summary.DiveCount++
		}
		if prof.Poke {
			summary.PokeCount++
		}
		if prof.AntiDive {
			summary.AntiDiveCount++
		}
		if prof.HighHeal {
			summary.HighHealCount++
		}
		if prof.HardCC {
			summary.hardCCCount++
		}
	}
	n := len(ids)
	summary.ChampionCount = n
	summary.Damage = normalizeDamageSplit(float64(sumPhys)/float64(n), float64(sumMagic)/float64(n), float64(sumTrue)/float64(n))

	if summary.Damage.Physical >= 72 {
		summary.Tags = append(summary.Tags, fmt.Sprintf("偏重物伤 %d%%", summary.Damage.Physical))
	} else if summary.Damage.Magic >= 72 {
		summary.Tags = append(summary.Tags, fmt.Sprintf("偏重法伤 %d%%", summary.Damage.Magic))
	} else if n >= 2 {
		summary.Tags = append(summary.Tags, "伤害均衡")
	}
	if n >= 3 && summary.TankCount == 0 {
		summary.Tags = append(summary.Tags, "缺前排")
	}
	if summary.TankCount >= 2 {
		summary.Tags = append(summary.Tags, "重装前排")
	}
	if summary.DiveCount >= 2 {
		summary.Tags = append(summary.Tags, "多突进")
	}
	if summary.HighHealCount >= 2 {
		summary.Tags = append(summary.Tags, "强回复")
	}
	if summary.PokeCount >= 3 {
		summary.Tags = append(summary.Tags, "强消耗")
	}
	return summary
}

// normalizeDamageSplit 使用最大余额法将三维浮点均值规整为总和严格等于 100 的整数百分比。
func normalizeDamageSplit(phys, magic, trueDmg float64) draftDamageSplit {
	vals := [3]float64{math.Max(0, phys), math.Max(0, magic), math.Max(0, trueDmg)}
	total := vals[0] + vals[1] + vals[2]
	if total <= 0 {
		return draftDamageSplit{}
	}
	var floors [3]int
	var rems [3]float64
	sum := 0
	for i := 0; i < 3; i++ {
		scaled := vals[i] * 100.0 / total
		floors[i] = int(math.Floor(scaled))
		rems[i] = scaled - float64(floors[i])
		sum += floors[i]
	}
	for sum < 100 {
		best := 0
		for i := 1; i < 3; i++ {
			if rems[i] > rems[best] {
				best = i
			}
		}
		floors[best]++
		rems[best] = -1
		sum++
	}
	return draftDamageSplit{
		Physical: floors[0],
		Magic:    floors[1],
		True:     floors[2],
	}
}

// draftCoachProEvidence 记录候选英雄在职业赛场面对目标敌方英雄的真实对位战绩。
type draftCoachProEvidence struct {
	Wins    int      `json:"wins"`
	Games   int      `json:"games"`
	WinRate float64  `json:"winRate"`
	Players []string `json:"players,omitempty"`
}

// draftCoachSynergy 记录候选英雄与当前已锁队友的最强 2v2 真实协同数据。
type draftCoachSynergy struct {
	AllyChampionID   int64   `json:"allyChampionId"`
	AllyChampionName string  `json:"allyChampionName"`
	WinRate          float64 `json:"winRate"`
	Games            int     `json:"games"`
	Delta            float64 `json:"delta"`
	priority         int
}

// draftCoachScoreBreakdown 拆解五维打分结果，便于前端展示与测试验证。
type draftCoachScoreBreakdown struct {
	Counter float64 `json:"counter"`
	Pro     float64 `json:"pro"`
	Synergy float64 `json:"synergy"`
	Comp    float64 `json:"comp"`
	Mastery float64 `json:"mastery"`
	Meta    float64 `json:"meta"`
}

// draftCoachRecommendation 表示五维反制选人推荐的单条候选英雄结果。
type draftCoachRecommendation struct {
	ChampionID     int64                    `json:"championId"`
	ChampionName   string                   `json:"championName"`
	Key            string                   `json:"key,omitempty"`
	Score          float64                  `json:"score"`
	WinRate        float64                  `json:"winRate,omitempty"`
	CounterDelta   float64                  `json:"counterDelta,omitempty"`
	CounterWinRate float64                  `json:"counterWinRate,omitempty"`
	CounterGames   int                      `json:"counterGames,omitempty"`
	CounterTier    string                   `json:"counterTier,omitempty"`
	Pro            *draftCoachProEvidence   `json:"pro,omitempty"`
	Synergy        *draftCoachSynergy       `json:"synergy,omitempty"`
	MasteryLevel   int64                    `json:"masteryLevel,omitempty"`
	MasteryPoints  int64                    `json:"masteryPoints,omitempty"`
	Tags           []string                 `json:"tags"`
	Scores         draftCoachScoreBreakdown `json:"scores"`
}

// draftCoachResponse 为 GET /api/gameplay/draft-coach 的完整 JSON 响应。
type draftCoachResponse struct {
	Position        string                     `json:"position"`
	EnemyChampionID int64                      `json:"enemyChampionId,omitempty"`
	Tier            string                     `json:"tier"`
	TeamAnalysis    draftTeamAnalysis          `json:"teamAnalysis"`
	Recommendations []draftCoachRecommendation `json:"recommendations"`
}

// handleGameplayDraftCoach 处理 GET /api/gameplay/draft-coach，融合五维数据输出 Top 5 反制选人推荐。
func (a *app) handleGameplayDraftCoach(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	query := r.URL.Query()
	position := normalizeCanonicalLane(query.Get("position"))
	if position == "" {
		http.Error(w, "分路参数无效", http.StatusBadRequest)
		return
	}
	enemyChampionID, err := parseOptionalChampionID(query.Get("enemyChampionId"))
	if err != nil {
		http.Error(w, "敌方英雄参数无效", http.StatusBadRequest)
		return
	}
	allyIDs, err := parseChampionIDList(query.Get("allyChampionIds"), 10)
	if err != nil {
		http.Error(w, "我方英雄列表无效", http.StatusBadRequest)
		return
	}
	enemyIDs, err := parseChampionIDList(query.Get("enemyChampionIds"), 10)
	if err != nil {
		http.Error(w, "敌方英雄列表无效", http.StatusBadRequest)
		return
	}
	bannedIDs, err := parseChampionIDList(query.Get("bannedChampionIds"), 20)
	if err != nil {
		http.Error(w, "禁用英雄列表无效", http.StatusBadRequest)
		return
	}
	tier := strings.ToLower(strings.TrimSpace(query.Get("tier")))
	if tier == "" {
		tier = "emerald_plus"
	}
	if !allowedChampionTiers[tier] {
		http.Error(w, "段位参数无效", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	response := a.buildDraftCoachResponse(ctx, position, enemyChampionID, allyIDs, enemyIDs, bannedIDs, tier)
	respondJSON(w, response)
}

type draftCounterStat struct {
	myWinRate float64
	games     int
	tier      string
}

type draftProCounterStat struct {
	wins       int
	games      int
	lplLckWins int
	players    []string
}

type draftRankedMeta struct {
	winRate float64
	games   int
	rank    int
}

// buildDraftCoachResponse 并行汇聚排位池、高分对位克制、职业对位实证、队友协同、阵容缺口与本机熟练度并综合打分。
func (a *app) buildDraftCoachResponse(ctx context.Context, position string, enemyChampionID int64, allyIDs, enemyIDs, bannedIDs []int64, tier string) draftCoachResponse {
	effectiveEnemyIDs := append([]int64(nil), enemyIDs...)
	if enemyChampionID > 0 {
		effectiveEnemyIDs = dedupePositiveIDs(append(effectiveEnemyIDs, enemyChampionID))
	}
	teamAnalysis := analyzeTeamComp(allyIDs, effectiveEnemyIDs)

	provider := a.championDataProvider()
	mcpClient := a.opggMCPClientFor()

	var (
		wg            sync.WaitGroup
		rankedMu      sync.Mutex
		rankedPool    = map[int64]draftRankedMeta{}
		countersMu    sync.Mutex
		masterRows    []opggCounter
		emeraldRows   []opggCounter
		proMu         sync.Mutex
		proStats      = map[int64]draftProCounterStat{}
		synergyMu     sync.Mutex
		synergyByCand = map[int64][]draftCoachSynergy{}
	)

	// 1. 拉取该分路排位登场候选池（短超时保护，离线回退先验表）。
	wg.Add(1)
	go func() {
		defer a.recoverPanic("draft_coach.loadRanked")
		defer wg.Done()
		rankCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		defer cancel()
		ranking, err := provider.loadRanked(rankCtx, tier, position)
		if err != nil {
			return
		}
		rankedMu.Lock()
		for _, row := range ranking.Rows {
			if row.ChampionID <= 0 {
				continue
			}
			rankedPool[int64(row.ChampionID)] = draftRankedMeta{
				winRate: row.WinRate,
				games:   row.Play,
				rank:    row.Rank,
			}
		}
		rankedMu.Unlock()
	}()

	// 2. 有对位敌方英雄时，并行拉取韩服 master_plus 与 emerald_plus 克制统计及职业赛场对位战绩。
	if enemyChampionID > 0 {
		wg.Add(1)
		go func() {
			defer a.recoverPanic("draft_coach.loadMasterCounters")
			defer wg.Done()
			cCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
			defer cancel()
			rows, err := loadOPGGCounterRowsRaw(cCtx, provider, int(enemyChampionID), position, "master_plus")
			if err == nil && len(rows) > 0 {
				countersMu.Lock()
				masterRows = rows
				countersMu.Unlock()
			}
		}()

		wg.Add(1)
		go func() {
			defer a.recoverPanic("draft_coach.loadEmeraldCounters")
			defer wg.Done()
			cCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
			defer cancel()
			fallbackTier := "emerald_plus"
			if tier != "" && tier != "master_plus" {
				fallbackTier = tier
			}
			rows, err := loadOPGGCounterRowsRaw(cCtx, provider, int(enemyChampionID), position, fallbackTier)
			if err == nil && len(rows) > 0 {
				countersMu.Lock()
				emeraldRows = rows
				countersMu.Unlock()
			}
		}()

		wg.Add(1)
		go func() {
			defer a.recoverPanic("draft_coach.loadProCounters")
			defer wg.Done()
			proCtx, cancel := context.WithTimeout(ctx, 2000*time.Millisecond)
			defer cancel()
			stats := a.loadProMatchupAgainstEnemy(proCtx, enemyChampionID, position)
			if len(stats) > 0 {
				proMu.Lock()
				proStats = stats
				proMu.Unlock()
			}
		}()
	}

	// 3. 选取至多 2 位优先搭档分路的已锁队友，并行查询 OP.GG MCP 2v2 真实协同。
	synergyAllies := selectPrioritySynergyAllies(position, allyIDs)
	for allyPriority, ally := range synergyAllies {
		allyCopy := ally
		priorityCopy := allyPriority
		wg.Add(1)
		go func() {
			defer a.recoverPanic("draft_coach.fetchSynergies")
			defer wg.Done()
			rows, err := mcpClient.fetchChampionSynergies(ctx, allyCopy.championID, allyCopy.lane, position)
			if err != nil || len(rows) == 0 {
				return
			}
			allyName := championDisplayName(provider, allyCopy.championID)
			synergyMu.Lock()
			for _, row := range rows {
				if row.SynergyChampionID <= 0 || row.Play <= 0 {
					continue
				}
				wr := resolveOPGGWinRatePct(row.Win, row.Play, row.WinRate)
				delta := bayesianDelta(wr, row.Play, draftCoachSynergyPriorWeight)
				synergyByCand[row.SynergyChampionID] = append(synergyByCand[row.SynergyChampionID], draftCoachSynergy{
					AllyChampionID:   allyCopy.championID,
					AllyChampionName: allyName,
					WinRate:          round1(wr),
					Games:            row.Play,
					Delta:            round2(delta),
					priority:         priorityCopy,
				})
			}
			synergyMu.Unlock()
		}()
	}

	wg.Wait()

	// 合并 master_plus 与 emerald_plus 克制统计：优先 master_plus，单英雄样本 <25 时回退 emerald_plus。
	fallbackTierName := "emerald_plus"
	if tier != "" && tier != "master_plus" {
		fallbackTierName = tier
	}
	counterByCand := mergeCounterStats(masterRows, emeraldRows, fallbackTierName)

	// 构建排除集合（我方已锁 + 敌方已锁 + 双方已 Ban）。
	excluded := make(map[int64]bool, len(allyIDs)+len(effectiveEnemyIDs)+len(bannedIDs))
	for _, id := range allyIDs {
		excluded[id] = true
	}
	for _, id := range effectiveEnemyIDs {
		excluded[id] = true
	}
	for _, id := range bannedIDs {
		excluded[id] = true
	}

	// 构建候选池：优先排位榜；若离线/空则回退 championLanePriors 中该分路先验 >= 0.15 的英雄。
	laneIdx := canonicalLaneIndex(position)
	candidates := make(map[int64]bool, len(rankedPool)+32)
	if len(rankedPool) > 0 {
		for id := range rankedPool {
			if id > 0 && !excluded[id] {
				candidates[id] = true
			}
		}
	} else if laneIdx >= 0 {
		for id, prior := range championLanePriors {
			if id > 0 && prior[laneIdx] >= 0.15 && !excluded[id] {
				candidates[id] = true
			}
		}
	}
	// 将高分克制或职业对位里出现且属于该分路常见先验（>=0.10）的英雄一并纳入候选，避免离线/窄榜漏掉核心 counter。
	if laneIdx >= 0 {
		for id := range counterByCand {
			if id > 0 && !excluded[id] && championLanePriors[id][laneIdx] >= 0.10 {
				candidates[id] = true
			}
		}
		for id := range proStats {
			if id > 0 && !excluded[id] && championLanePriors[id][laneIdx] >= 0.10 {
				candidates[id] = true
			}
		}
	}

	// 纯本机读取已连接客户端的熟练度缓存（不外发）。
	localMasteries, top10Rank := a.snapshotLocalMasteries()

	scored := make([]draftCoachRecommendation, 0, len(candidates))
	for candID := range candidates {
		rec := scoreDraftCandidate(
			provider,
			candID,
			teamAnalysis,
			rankedPool[candID],
			counterByCand[candID],
			proStats[candID],
			synergyByCand[candID],
			localMasteries[candID],
			top10Rank[candID],
		)
		scored = append(scored, rec)
	}

	// 按总分倒序排序，平分按克制净胜率差、对位样本量、熟练分与英雄 ID 稳定决胜。
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].Score != scored[j].Score {
			return scored[i].Score > scored[j].Score
		}
		if scored[i].CounterDelta != scored[j].CounterDelta {
			return scored[i].CounterDelta > scored[j].CounterDelta
		}
		if scored[i].CounterGames != scored[j].CounterGames {
			return scored[i].CounterGames > scored[j].CounterGames
		}
		if scored[i].MasteryPoints != scored[j].MasteryPoints {
			return scored[i].MasteryPoints > scored[j].MasteryPoints
		}
		return scored[i].ChampionID < scored[j].ChampionID
	})
	if len(scored) > draftCoachTopLimit {
		scored = scored[:draftCoachTopLimit]
	}

	return draftCoachResponse{
		Position:        position,
		EnemyChampionID: enemyChampionID,
		Tier:            tier,
		TeamAnalysis:    teamAnalysis,
		Recommendations: scored,
	}
}

// scoreDraftCandidate 计算单个候选英雄的五维综合得分与展示短签。
func scoreDraftCandidate(
	provider *championProvider,
	candID int64,
	teamAnalysis draftTeamAnalysis,
	meta draftRankedMeta,
	counter draftCounterStat,
	pro draftProCounterStat,
	synergies []draftCoachSynergy,
	mastery ChampionMastery,
	masteryRank int,
) draftCoachRecommendation {
	rec := draftCoachRecommendation{
		ChampionID:   candID,
		ChampionName: championDisplayName(provider, candID),
		Key:          championKeyForID(provider, candID),
		WinRate:      round1(meta.winRate),
		Tags:         []string{},
	}

	var breakdown draftCoachScoreBreakdown

	// 维度一：职业赛场对位实证
	if pro.games > 0 {
		winRate := float64(pro.wins) * 100.0 / float64(pro.games)
		rec.Pro = &draftCoachProEvidence{
			Wins:    pro.wins,
			Games:   pro.games,
			WinRate: round1(winRate),
			Players: pro.players,
		}
		if (pro.games >= 2 && winRate >= 50.0) || pro.lplLckWins >= 1 {
			lplBonus := math.Min(2.0, float64(pro.lplLckWins)) * 2.0
			breakdown.Pro = clampFloat(7.0+float64(pro.wins)*3.0+math.Max(0, winRate-50.0)*0.12+lplBonus, 0, 22.0)
			tag := fmt.Sprintf("职业 %d胜%d负", pro.wins, pro.games-pro.wins)
			if len(pro.players) > 0 {
				tag += " · " + strings.Join(pro.players, "/")
			}
			rec.Tags = append(rec.Tags, tag)
		}
	}

	// 维度二：韩服高分绝活段对位克制（贝叶斯样本收缩，样本 <25 不给克制高分）
	var rawCounterDelta float64
	if counter.games > 0 {
		rawCounterDelta = bayesianDelta(counter.myWinRate, counter.games, draftCoachCounterPriorWeight)
		rec.CounterWinRate = round1(counter.myWinRate)
		rec.CounterGames = counter.games
		rec.CounterTier = counter.tier
		rec.CounterDelta = round2(rawCounterDelta)
		if counter.games >= draftCoachMinCounterGames {
			breakdown.Counter = clampFloat(rawCounterDelta*6.0, -32.0, 32.0)
			if rawCounterDelta >= 1.2 {
				rec.Tags = append(rec.Tags, fmt.Sprintf("高分克制 +%.1f%%", rawCounterDelta))
			}
		}
	}

	// 维度三：队友 2v2 真实协同（贝叶斯收缩）
	if len(synergies) > 0 {
		var best *draftCoachSynergy
		totalSynScore := 0.0
		for i := range synergies {
			s := synergies[i]
			if s.Games >= 30 && s.Delta > 0 {
				totalSynScore += clampFloat(s.Delta*4.0, 0, 14.0)
				if best == nil || s.Delta > best.Delta ||
					(s.Delta == best.Delta && s.Games > best.Games) ||
					(s.Delta == best.Delta && s.Games == best.Games && s.priority < best.priority) ||
					(s.Delta == best.Delta && s.Games == best.Games && s.priority == best.priority && s.AllyChampionID < best.AllyChampionID) {
					copied := s
					best = &copied
				}
			}
		}
		breakdown.Synergy = math.Min(18.0, totalSynScore)
		if best != nil {
			rec.Synergy = best
			if best.Delta >= 1.0 {
				rec.Tags = append(rec.Tags, fmt.Sprintf("配%s %.1f%%", best.AllyChampionName, best.WinRate))
			}
		}
	}

	// 维度四：5v5 阵容缺口修补与硬机制克制
	prof, _ := championCombatProfileFor(candID)
	if teamAnalysis.Ally.ChampionCount >= 2 {
		if teamAnalysis.Ally.Damage.Magic < 22 && prof.MagicPct >= 55 {
			breakdown.Comp += 9.0
			rec.Tags = append(rec.Tags, "补法伤")
		}
		if teamAnalysis.Ally.Damage.Physical < 22 && prof.PhysicalPct >= 55 {
			breakdown.Comp += 9.0
			rec.Tags = append(rec.Tags, "补物伤")
		}
		if teamAnalysis.Ally.TankCount == 0 && prof.Tank {
			breakdown.Comp += 9.0
			rec.Tags = append(rec.Tags, "补前排")
		}
	}
	if teamAnalysis.Enemy.DiveCount >= 2 && prof.AntiDive {
		breakdown.Comp += 8.0
		rec.Tags = append(rec.Tags, "防突进")
	}
	if teamAnalysis.Enemy.TankCount >= 2 && prof.TankBuster {
		breakdown.Comp += 8.0
		rec.Tags = append(rec.Tags, "打前排")
	}

	// 维度五：本人熟练英雄池加权（封顶 +12；若被严重克制 <= -2.5% 则限幅，绝不强顶第 1）
	if mastery.ChampionID > 0 && (mastery.ChampionLevel >= 7 || masteryRank > 0) {
		rec.MasteryLevel = mastery.ChampionLevel
		rec.MasteryPoints = mastery.ChampionPoints
		bonus := 7.0
		switch {
		case (masteryRank > 0 && masteryRank <= 3) || mastery.ChampionLevel >= 12:
			bonus = draftCoachMasteryCap
		case (masteryRank > 0 && masteryRank <= 5) || mastery.ChampionLevel >= 10:
			bonus = 10.0
		case (masteryRank > 0 && masteryRank <= 10) || mastery.ChampionLevel >= 8:
			bonus = 8.5
		}
		if bonus > draftCoachMasteryCap {
			bonus = draftCoachMasteryCap
		}
		if counter.games >= draftCoachMinCounterGames && rawCounterDelta <= draftCoachSevereCounterDelta {
			bonus = math.Min(bonus, 5.0)
		}
		breakdown.Mastery = bonus
		rec.Tags = append(rec.Tags, "熟练")
	}

	// 基础版本强度微调：无明显克制差时按分路胜率自然排序
	if meta.games >= 50 && meta.winRate > 0 {
		breakdown.Meta = clampFloat((meta.winRate-50.0)*1.2, -4.0, 4.0)
	}

	breakdown.Counter = round2(breakdown.Counter)
	breakdown.Pro = round2(breakdown.Pro)
	breakdown.Synergy = round2(breakdown.Synergy)
	breakdown.Comp = round2(breakdown.Comp)
	breakdown.Mastery = round2(breakdown.Mastery)
	breakdown.Meta = round2(breakdown.Meta)

	total := 50.0 + breakdown.Counter + breakdown.Pro + breakdown.Synergy + breakdown.Comp + breakdown.Mastery + breakdown.Meta
	rec.Score = round1(total)
	rec.Scores = breakdown
	return rec
}

// mergeCounterStats 合并 master_plus（优先）与回退段位（默认 emerald_plus）的敌方对位数据。
// 注意：opggCounter 来自敌方英雄视角，故我方胜率 = (play - win) / play * 100。
func mergeCounterStats(masterRows, fallbackRows []opggCounter, fallbackTier string) map[int64]draftCounterStat {
	result := make(map[int64]draftCounterStat, len(masterRows)+len(fallbackRows))
	for _, row := range fallbackRows {
		if row.ChampionID <= 0 || row.Play <= 0 {
			continue
		}
		myWinRate := float64(row.Play-row.Win) * 100.0 / float64(row.Play)
		result[int64(row.ChampionID)] = draftCounterStat{
			myWinRate: myWinRate,
			games:     row.Play,
			tier:      fallbackTier,
		}
	}
	for _, row := range masterRows {
		if row.ChampionID <= 0 || row.Play <= 0 {
			continue
		}
		candID := int64(row.ChampionID)
		// master_plus 样本充足（>=25）优先覆盖；若回退段位也无记录，则保留 master_plus 原始记录。
		if row.Play >= draftCoachMinCounterGames || result[candID].games == 0 {
			myWinRate := float64(row.Play-row.Win) * 100.0 / float64(row.Play)
			result[candID] = draftCounterStat{
				myWinRate: myWinRate,
				games:     row.Play,
				tier:      "master_plus",
			}
		}
	}
	return result
}

// loadOPGGCounterRowsRaw 复用 OP.GG 结构化详情的精确请求与缓存键，直接提取 counters 原始切片，
// 避免冷启动未拉取 catalog 时因 championMeta 为空而丢弃全部克制行。
func loadOPGGCounterRowsRaw(ctx context.Context, provider *championProvider, championID int, position, tier string) ([]opggCounter, error) {
	if provider == nil || championID <= 0 {
		return nil, errors.New("invalid champion provider")
	}
	spec, requestPath, query, err := opggDetailRequest("ranked", championID, position, tier)
	if err != nil {
		return nil, err
	}
	query, dataVersion, err := provider.applyOPGGRequestVersion(ctx, spec, query)
	if err != nil {
		return nil, err
	}
	requestPosition := spec.requestPosition(position)
	cacheKey := opggDetailCacheKey("ranked", spec.Region, championID, requestPosition, tier, dataVersion)
	data, _, err := provider.fetchWithMetadataCacheKey(ctx, opggChampionHost, requestPath, query, championJSONMax, "application/json", cacheKey)
	if err != nil {
		return nil, err
	}
	var payload opggStructuredDetail
	if json.Unmarshal(data, &payload) != nil || (payload.Data.Summary.ID != 0 && payload.Data.Summary.ID != championID) {
		return nil, errors.New("OP.GG champion counters response changed")
	}
	if len(payload.Data.Counters) > 0 {
		return payload.Data.Counters, nil
	}
	for _, posRow := range payload.Data.Summary.Positions {
		if normalizeCanonicalLane(posRow.Name) == normalizeCanonicalLane(position) && len(posRow.Counters) > 0 {
			return posRow.Counters, nil
		}
	}
	return nil, nil
}

// loadProMatchupAgainstEnemy 复用 proRuneProvider 读取敌方英雄最新赛段的职业比赛，
// 统计同分路对手（OpponentGamePlayer）面对敌方英雄时的胜场、总场次及代表选手（优先 LPL/LCK）。
func (a *app) loadProMatchupAgainstEnemy(ctx context.Context, enemyChampionID int64, position string) map[int64]draftProCounterStat {
	result := map[int64]draftProCounterStat{}
	if a == nil || enemyChampionID <= 0 || position == "" {
		return result
	}
	source := a.proRuneSource()
	if source == nil {
		return result
	}

	readCachedRows := func() []proOPGGBuild {
		source.mu.Lock()
		defer source.mu.Unlock()
		if cached, ok := source.opggBuilds[int(enemyChampionID)]; ok && len(cached.Rows) > 0 {
			return append([]proOPGGBuild(nil), cached.Rows...)
		}
		if budget, ok := source.opggBudgetCache[int(enemyChampionID)]; ok && len(budget.Rows) > 0 {
			return append([]proOPGGBuild(nil), budget.Rows...)
		}
		return nil
	}

	rows := readCachedRows()
	if len(rows) == 0 {
		// 冷缓存时带短超时触发一次职业符文拉取，失败静默降级不阻塞推荐。
		_, _ = source.opggRecommend(ctx, int(enemyChampionID), position, false)
		rows = readCachedRows()
	}
	if len(rows) == 0 {
		return result
	}

	type playerEntry struct {
		name     string
		priority bool
		won      bool
	}
	playerPool := map[int64][]playerEntry{}
	seenGames := map[string]bool{}
	for _, row := range rows {
		if row.OpponentGamePlayer == nil {
			continue
		}
		if normalizeCanonicalLane(row.Position) != position {
			continue
		}
		oppID, err := strconv.ParseInt(strings.TrimSpace(row.OpponentGamePlayer.ChampionID), 10, 64)
		if err != nil || oppID <= 0 || oppID == enemyChampionID {
			continue
		}
		if row.Game.Winner == nil || strings.TrimSpace(row.Game.Winner.ID) == "" || strings.TrimSpace(row.Team.ID) == "" {
			continue
		}
		dedupKey := row.Game.ID + "|" + strconv.FormatInt(oppID, 10)
		if row.Game.ID != "" {
			if seenGames[dedupKey] {
				continue
			}
			seenGames[dedupKey] = true
		}
		candWon := row.Game.Winner.ID != row.Team.ID
		isPriorityRegion := row.League == "LPL" || row.League == "LCK" || proOPGGTeamRegion(row.OpponentGamePlayer.Team.ID) != ""
		stat := result[oppID]
		stat.games++
		if candWon {
			stat.wins++
			if isPriorityRegion {
				stat.lplLckWins++
			}
		}
		result[oppID] = stat
		nick := strings.TrimSpace(row.OpponentGamePlayer.Player.NickName)
		if nick != "" {
			playerPool[oppID] = append(playerPool[oppID], playerEntry{
				name:     nick,
				priority: isPriorityRegion,
				won:      candWon,
			})
		}
	}
	for oppID, entries := range playerPool {
		sort.SliceStable(entries, func(i, j int) bool {
			if entries[i].priority != entries[j].priority {
				return entries[i].priority
			}
			if entries[i].won != entries[j].won {
				return entries[i].won
			}
			return entries[i].name < entries[j].name
		})
		seenName := map[string]bool{}
		picked := make([]string, 0, 2)
		for _, e := range entries {
			key := strings.ToLower(e.name)
			if seenName[key] {
				continue
			}
			seenName[key] = true
			picked = append(picked, e.name)
			if len(picked) >= 2 {
				break
			}
		}
		stat := result[oppID]
		stat.players = picked
		result[oppID] = stat
	}
	return result
}

type prioritySynergyAlly struct {
	championID int64
	lane       string
	priority   int
}

// selectPrioritySynergyAllies 从已锁队友中按中野/下辅/上野搭档优先级选出最多 2 位用于 2v2 协同查询。
func selectPrioritySynergyAllies(myPosition string, allyIDs []int64) []prioritySynergyAlly {
	laneOrder := map[string][]string{
		"mid":     {"jungle", "support", "top", "adc"},
		"jungle":  {"mid", "top", "support", "adc"},
		"adc":     {"support", "jungle", "mid", "top"},
		"support": {"adc", "jungle", "mid", "top"},
		"top":     {"jungle", "mid", "support", "adc"},
	}[myPosition]
	rankOf := make(map[string]int, len(laneOrder))
	for i, lane := range laneOrder {
		rankOf[lane] = i + 1
	}
	chosen := make([]prioritySynergyAlly, 0, len(allyIDs))
	for _, id := range dedupePositiveIDs(allyIDs) {
		lane := championPrimaryLane(id)
		if lane == "" || lane == myPosition {
			continue
		}
		prio := rankOf[lane]
		if prio == 0 {
			prio = 99
		}
		chosen = append(chosen, prioritySynergyAlly{championID: id, lane: lane, priority: prio})
	}
	sort.SliceStable(chosen, func(i, j int) bool {
		if chosen[i].priority != chosen[j].priority {
			return chosen[i].priority < chosen[j].priority
		}
		return chosen[i].championID < chosen[j].championID
	})
	if len(chosen) > 2 {
		chosen = chosen[:2]
	}
	return chosen
}

// snapshotLocalMasteries 纯本机复制已连接客户端缓存的英雄熟练度并计算前 10 排名，绝不外发。
func (a *app) snapshotLocalMasteries() (map[int64]ChampionMastery, map[int64]int) {
	if a == nil {
		return nil, nil
	}
	a.mu.RLock()
	raw := a.masteries
	if len(raw) == 0 {
		a.mu.RUnlock()
		return nil, nil
	}
	copied := make(map[int64]ChampionMastery, len(raw))
	list := make([]ChampionMastery, 0, len(raw))
	for id, m := range raw {
		if id <= 0 {
			continue
		}
		if m.ChampionID == 0 {
			m.ChampionID = id
		}
		copied[id] = m
		list = append(list, m)
	}
	a.mu.RUnlock()

	sort.Slice(list, func(i, j int) bool {
		if list[i].ChampionPoints != list[j].ChampionPoints {
			return list[i].ChampionPoints > list[j].ChampionPoints
		}
		if list[i].ChampionLevel != list[j].ChampionLevel {
			return list[i].ChampionLevel > list[j].ChampionLevel
		}
		return list[i].ChampionID < list[j].ChampionID
	})
	top10 := make(map[int64]int, 10)
	for i := 0; i < len(list) && i < 10; i++ {
		top10[list[i].ChampionID] = i + 1
	}
	return copied, top10
}

// ============================================================================
// P4：对位与战术接口 GET /api/gameplay/tactics
// ============================================================================

// tacticsGameLengthPoint 表示对位在不同对局时长区间的胜率强弱节点。
type tacticsGameLengthPoint struct {
	GameLength int     `json:"gameLength"`
	Label      string  `json:"label"`
	WinRate    float64 `json:"winRate"`
	Average    float64 `json:"average"`
	Rank       int     `json:"rank,omitempty"`
}

// tacticsRunePage 表示可直接传给 POST /api/gameplay/runes/apply 的完整 9 符文对位专属方案。
type tacticsRunePage struct {
	ChampionID      int64   `json:"championId"`
	ChampionName    string  `json:"championName"`
	Source          string  `json:"source"`
	PrimaryStyleID  int64   `json:"primaryStyleId"`
	SubStyleID      int64   `json:"subStyleId"`
	SelectedPerkIDs []int64 `json:"selectedPerkIds"`
	StatModIDs      []int64 `json:"statModIds"`
	Spell1ID        int64   `json:"spell1Id,omitempty"`
	Spell2ID        int64   `json:"spell2Id,omitempty"`
	WinRate         float64 `json:"winRate,omitempty"`
	PickRate        float64 `json:"pickRate,omitempty"`
	Games           int     `json:"games,omitempty"`
	DiffPerkIDs     []int64 `json:"diffPerkIds"`
}

// tacticsItemRecommendation 表示对位出门装、鞋子、核心装或针对性功能散件建议。
type tacticsItemRecommendation struct {
	ItemIDs  []int64 `json:"itemIds"`
	WinRate  float64 `json:"winRate,omitempty"`
	PickRate float64 `json:"pickRate,omitempty"`
	Games    int     `json:"games,omitempty"`
	Tag      string  `json:"tag,omitempty"`
	Reason   string  `json:"reason,omitempty"`
}

// tacticsMatchupGuide 聚合 1v1 对位态势、时长走势、专属 9 符文及针对出装建议。
type tacticsMatchupGuide struct {
	Source            string                      `json:"source"`
	ChampionID        int64                       `json:"championId"`
	EnemyChampionID   int64                       `json:"enemyChampionId"`
	Position          string                      `json:"position"`
	WinRate           float64                     `json:"winRate,omitempty"`
	Games             int                         `json:"games,omitempty"`
	LaneAdvantage     string                      `json:"laneAdvantage"`
	SoloKillAdvantage string                      `json:"soloKillAdvantage"`
	GameLengths       []tacticsGameLengthPoint    `json:"gameLengths,omitempty"`
	RunePage          *tacticsRunePage            `json:"runePage,omitempty"`
	StarterItems      []tacticsItemRecommendation `json:"starterItems,omitempty"`
	Boots             []tacticsItemRecommendation `json:"boots,omitempty"`
	CoreItems         []tacticsItemRecommendation `json:"coreItems,omitempty"`
	SituationalItems  []tacticsItemRecommendation `json:"situationalItems,omitempty"`
}

// tacticsPatchChange 表示内置最新版本更新中与我方或对位敌方相关的精炼改动摘要。
type tacticsPatchChange struct {
	Version      string   `json:"version"`
	ChampionID   int64    `json:"championId"`
	ChampionName string   `json:"championName"`
	Side         string   `json:"side"`      // "self" 或 "enemy"
	Direction    string   `json:"direction"` // "buff" / "nerf" / "adjust"
	Summary      []string `json:"summary"`
}

// tacticsResponse 为 GET /api/gameplay/tactics 的完整响应。
type tacticsResponse struct {
	ChampionID       int64                       `json:"championId,omitempty"`
	EnemyChampionID  int64                       `json:"enemyChampionId,omitempty"`
	Position         string                      `json:"position,omitempty"`
	Tier             string                      `json:"tier"`
	TeamAnalysis     *draftTeamAnalysis          `json:"teamAnalysis,omitempty"`
	Matchup          *tacticsMatchupGuide        `json:"matchup,omitempty"`
	SituationalItems []tacticsItemRecommendation `json:"situationalItems,omitempty"`
	EnemyAbilities   []gameplayChampionAbility   `json:"enemyAbilities,omitempty"`
	PatchChanges     []tacticsPatchChange        `json:"patchChanges,omitempty"`
}

// handleGameplayTactics 处理 GET /api/gameplay/tactics，并行汇总阵容横评、对位战术、敌方技能冷却与版本改动。
func (a *app) handleGameplayTactics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	query := r.URL.Query()
	championID, err := parseOptionalChampionID(query.Get("championId"))
	if err != nil {
		http.Error(w, "英雄参数无效", http.StatusBadRequest)
		return
	}
	enemyChampionID, err := parseOptionalChampionID(query.Get("enemyChampionId"))
	if err != nil {
		http.Error(w, "敌方英雄参数无效", http.StatusBadRequest)
		return
	}
	rawPos := strings.TrimSpace(query.Get("position"))
	position := ""
	if rawPos != "" {
		position = normalizeCanonicalLane(rawPos)
		if position == "" {
			http.Error(w, "分路参数无效", http.StatusBadRequest)
			return
		}
	}
	allyIDs, err := parseChampionIDList(query.Get("allyChampionIds"), 10)
	if err != nil {
		http.Error(w, "我方英雄列表无效", http.StatusBadRequest)
		return
	}
	enemyIDs, err := parseChampionIDList(query.Get("enemyChampionIds"), 10)
	if err != nil {
		http.Error(w, "敌方英雄列表无效", http.StatusBadRequest)
		return
	}
	tier := strings.ToLower(strings.TrimSpace(query.Get("tier")))
	if tier == "" {
		tier = "emerald_plus"
	}
	if !allowedChampionTiers[tier] {
		http.Error(w, "段位参数无效", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	response := a.buildTacticsResponse(ctx, championID, enemyChampionID, position, allyIDs, enemyIDs, tier)
	respondJSON(w, response)
}

// buildTacticsResponse 并行收集 4 个战术子模块（零 Riot API 额度，各自独立超时保护、互不阻塞）。
func (a *app) buildTacticsResponse(ctx context.Context, championID, enemyChampionID int64, position string, allyIDs, enemyIDs []int64, tier string) tacticsResponse {
	effectiveAllyIDs := append([]int64(nil), allyIDs...)
	if championID > 0 {
		effectiveAllyIDs = dedupePositiveIDs(append(effectiveAllyIDs, championID))
	}
	effectiveEnemyIDs := append([]int64(nil), enemyIDs...)
	if enemyChampionID > 0 {
		effectiveEnemyIDs = dedupePositiveIDs(append(effectiveEnemyIDs, enemyChampionID))
	}

	resp := tacticsResponse{
		ChampionID:      championID,
		EnemyChampionID: enemyChampionID,
		Position:        position,
		Tier:            tier,
	}

	// 1. 双方 5v5 阵容横评（只要敌或我 >=1 人即返回）
	var teamAnalysis draftTeamAnalysis
	if len(effectiveAllyIDs) > 0 || len(effectiveEnemyIDs) > 0 {
		teamAnalysis = analyzeTeamComp(effectiveAllyIDs, effectiveEnemyIDs)
		copied := teamAnalysis
		resp.TeamAnalysis = &copied
	}

	// 针对性散件（结合我方英雄定位与敌方 5 人规则）
	situational := buildSituationalItems(championID, position, teamAnalysis.Enemy)
	if len(situational) > 0 {
		resp.SituationalItems = situational
	}

	// 4. 内置最新版本（26.24）我方与对位敌方改动摘要（纯内存检索，无改动返回 nil）
	resp.PatchChanges = a.lookupLatestPatchChanges(championID, enemyChampionID)

	var (
		wg        sync.WaitGroup
		matchup   *tacticsMatchupGuide
		abilities []gameplayChampionAbility
		resultMu  sync.Mutex
	)

	// 2. 1v1 对位深度指南（OP.GG MCP 优先，失败回退常规对位胜率）
	if championID > 0 && enemyChampionID > 0 && position != "" {
		wg.Add(1)
		go func() {
			defer a.recoverPanic("draft_coach.loadTacticsMatchup")
			defer wg.Done()
			guide := a.loadTacticsMatchup(ctx, championID, enemyChampionID, position, tier, teamAnalysis.Enemy, situational)
			resultMu.Lock()
			matchup = guide
			resultMu.Unlock()
		}()
	}

	// 3. 对位敌方英雄 Q/W/E/R 技能冷却窗口（兼容未连接客户端时自动走 Data Dragon 兜底）
	if enemyChampionID > 0 {
		wg.Add(1)
		go func() {
			defer a.recoverPanic("draft_coach.loadEnemyAbilities")
			defer wg.Done()
			abCtx, cancel := context.WithTimeout(ctx, 3500*time.Millisecond)
			defer cancel()
			loaded := a.loadEnemyAbilitiesSafe(abCtx, enemyChampionID)
			if len(loaded) > 0 {
				resultMu.Lock()
				abilities = loaded
				resultMu.Unlock()
			}
		}()
	}

	wg.Wait()
	resp.Matchup = matchup
	resp.EnemyAbilities = abilities
	return resp
}

// loadTacticsMatchup 拉取 OP.GG MCP 对位指南并融合敌方 5 人针对鞋/散件；失败时降级到常规对位统计。
func (a *app) loadTacticsMatchup(ctx context.Context, championID, enemyChampionID int64, position, tier string, enemySide draftTeamSideSummary, situational []tacticsItemRecommendation) *tacticsMatchupGuide {
	provider := a.championDataProvider()
	mcpClient := a.opggMCPClientFor()

	result := &tacticsMatchupGuide{
		Source:            "opgg-mcp",
		ChampionID:        championID,
		EnemyChampionID:   enemyChampionID,
		Position:          position,
		LaneAdvantage:     "even",
		SoloKillAdvantage: "even",
		SituationalItems:  situational,
	}

	guide, err := mcpClient.fetchLaneMatchupGuide(ctx, championID, enemyChampionID, position)
	if err == nil && guide != nil {
		// 匹配真实对位胜率与场次
		for _, c := range guide.Counters {
			if c.ChampionID == enemyChampionID && c.Play > 0 {
				result.WinRate = round1(float64(c.Win) * 100.0 / float64(c.Play))
				result.Games = c.Play
				break
			}
		}
		// 若 MCP 未带 counters 条目，补拉常规对位胜率
		if result.Games == 0 {
			if wr, games, ok := loadFallbackLaneMatchup(ctx, provider, championID, enemyChampionID, position, tier); ok {
				result.WinRate = wr
				result.Games = games
			}
		}
		result.LaneAdvantage = resolveAdvantageSide(guide.LaneAdvantageChampion, provider, championID, enemyChampionID)
		result.SoloKillAdvantage = resolveAdvantageSide(guide.LaneSoloKillAdvantageChampion, provider, championID, enemyChampionID)
		result.GameLengths = buildTacticsGameLengths(guide.GameLengths)
		result.RunePage = buildTacticsRunePage(provider, championID, position, guide.Runes, guide.SummonerSpells)
		result.StarterItems = buildTacticsItems(guide.StarterItems, 2)
		result.Boots = overlayEnemyBootRules(buildTacticsItems(guide.Boots, 2), enemySide)
		result.CoreItems = buildTacticsItems(guide.CoreItems, 3)
		return result
	}

	// MCP 超时或不可用时静默降级至常规 OP.GG 对位数据，确保至少返回真实胜率、场次与针对出装。
	result.Source = "opgg-fallback"
	if wr, games, ok := loadFallbackLaneMatchup(ctx, provider, championID, enemyChampionID, position, tier); ok {
		result.WinRate = wr
		result.Games = games
	}
	result.Boots = overlayEnemyBootRules(nil, enemySide)
	return result
}

// loadFallbackLaneMatchup 在 MCP 失败时复用既有排位详情缓存提取 1v1 对位胜率与场次。
func loadFallbackLaneMatchup(ctx context.Context, provider *championProvider, championID, enemyChampionID int64, position, tier string) (float64, int, bool) {
	fbCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	rows, err := loadOPGGCounterRowsRaw(fbCtx, provider, int(championID), position, tier)
	if err != nil {
		return 0, 0, false
	}
	for _, row := range rows {
		if int64(row.ChampionID) == enemyChampionID && row.Play > 0 {
			return round1(float64(row.Win) * 100.0 / float64(row.Play)), row.Play, true
		}
	}
	return 0, 0, false
}

// resolveAdvantageSide 将 OP.GG 返回的优势英雄英文名映射为 "self" / "enemy" / "even"。
func resolveAdvantageSide(label string, provider *championProvider, championID, enemyChampionID int64) string {
	norm := normalizeAdvantageToken(label)
	if norm == "" || norm == "even" {
		return "even"
	}
	if matchesChampionToken(norm, provider, championID) {
		return "self"
	}
	if matchesChampionToken(norm, provider, enemyChampionID) {
		return "enemy"
	}
	return "even"
}

func normalizeAdvantageToken(value string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(value)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func matchesChampionToken(norm string, provider *championProvider, championID int64) bool {
	if norm == "" || championID <= 0 {
		return false
	}
	if key := championKeyForID(provider, championID); key != "" {
		if normalizeAdvantageToken(key) == norm || normalizeAdvantageToken(championOPGGSlug(key)) == norm {
			return true
		}
	}
	if mcpName := championIDToOPGGMCPName(championID); mcpName != "" && normalizeAdvantageToken(mcpName) == norm {
		return true
	}
	if provider != nil {
		provider.mu.Lock()
		meta := provider.championMeta[int(championID)]
		provider.mu.Unlock()
		if meta.NameEN != "" && normalizeAdvantageToken(meta.NameEN) == norm {
			return true
		}
		if meta.Slug != "" && normalizeAdvantageToken(meta.Slug) == norm {
			return true
		}
	}
	return false
}

// buildTacticsGameLengths 将 OP.GG 时长分段走势按时长升序规范化为前端易渲染节点。
func buildTacticsGameLengths(raw []opggMCPGameLength) []tacticsGameLengthPoint {
	if len(raw) == 0 {
		return nil
	}
	sorted := append([]opggMCPGameLength(nil), raw...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].GameLength < sorted[j].GameLength })
	out := make([]tacticsGameLengthPoint, 0, len(sorted))
	for _, item := range sorted {
		wr := item.Rate
		if wr <= 1.0 {
			wr *= 100.0
		}
		avg := item.Average
		if avg <= 1.0 {
			avg *= 100.0
		}
		out = append(out, tacticsGameLengthPoint{
			GameLength: item.GameLength,
			Label:      gameLengthBucketLabel(item.GameLength),
			WinRate:    round1(wr),
			Average:    round1(avg),
			Rank:       item.Rank,
		})
	}
	return out
}

func gameLengthBucketLabel(length int) string {
	switch {
	case length <= 0:
		return "0-25分"
	case length <= 25:
		return "25-30分"
	case length <= 30:
		return "30-35分"
	case length <= 35:
		return "35-40分"
	default:
		return "40分+"
	}
}

// buildTacticsRunePage 选出对位最优完整 9 符文方案，并与进程缓存中的常规 OP.GG 符文对比标出 diffPerkIds。
func buildTacticsRunePage(provider *championProvider, championID int64, position string, runes []opggMCPRune, spells []opggMCPItemGroup) *tacticsRunePage {
	bestIdx := -1
	bestScore := -1.0
	for i, r := range runes {
		if r.PrimaryPageID <= 0 || r.SecondaryPageID <= 0 || r.PrimaryPageID == r.SecondaryPageID {
			continue
		}
		if len(r.PrimaryRuneIDs) != 4 || len(r.SecondaryRuneIDs) != 2 || len(r.StatModIDs) != 3 {
			continue
		}
		wr := 50.0
		if r.Play > 0 {
			wr = float64(r.Win) * 100.0 / float64(r.Play)
		}
		// 兼顾样本登场率与胜率，防止极小样本噪音覆盖主流对位符文。
		score := float64(r.Play) * (0.5 + wr/100.0)
		if score > bestScore {
			bestScore = score
			bestIdx = i
		}
	}
	if bestIdx < 0 {
		return nil
	}
	chosen := runes[bestIdx]
	selected := make([]int64, 0, 9)
	selected = append(selected, chosen.PrimaryRuneIDs...)
	selected = append(selected, chosen.SecondaryRuneIDs...)
	selected = append(selected, chosen.StatModIDs...)
	statMods := append([]int64(nil), chosen.StatModIDs...)

	var wr, pr float64
	if chosen.Play > 0 {
		wr = round1(float64(chosen.Win) * 100.0 / float64(chosen.Play))
	}
	if chosen.PickRate > 0 {
		pr = chosen.PickRate
		if pr <= 1.0 {
			pr *= 100.0
		}
		pr = round1(pr)
	}

	var spell1, spell2 int64
	for _, s := range spells {
		if len(s.IDs) == 2 && s.IDs[0] > 0 && s.IDs[1] > 0 && s.IDs[0] != s.IDs[1] {
			spell1, spell2 = s.IDs[0], s.IDs[1]
			break
		}
	}

	diffIDs := computeRuneDiffFromCachedRegular(provider, championID, position, selected)

	return &tacticsRunePage{
		ChampionID:      championID,
		ChampionName:    championDisplayName(provider, championID),
		Source:          "对位推荐",
		PrimaryStyleID:  chosen.PrimaryPageID,
		SubStyleID:      chosen.SecondaryPageID,
		SelectedPerkIDs: selected,
		StatModIDs:      statMods,
		Spell1ID:        spell1,
		Spell2ID:        spell2,
		WinRate:         wr,
		PickRate:        pr,
		Games:           chosen.Play,
		DiffPerkIDs:     diffIDs,
	}
}

// computeRuneDiffFromCachedRegular 零网络读取进程内常规 OP.GG 推荐符文缓存，标出对位符文相对通用符文的差异点。
func computeRuneDiffFromCachedRegular(provider *championProvider, championID int64, position string, matchupPerks []int64) []int64 {
	regularPerks := lookupCachedRegularOPGGRunePerks(provider, championID, position)
	if len(regularPerks) == 0 {
		return []int64{}
	}
	regularSet := make(map[int64]bool, len(regularPerks))
	for _, id := range regularPerks {
		regularSet[id] = true
	}
	diff := make([]int64, 0, len(matchupPerks))
	seen := make(map[int64]bool, len(matchupPerks))
	for _, id := range matchupPerks {
		if !regularSet[id] && !seen[id] {
			seen[id] = true
			diff = append(diff, id)
		}
	}
	return diff
}

// lookupCachedRegularOPGGRunePerks 仅从 championProvider 进程内存缓存中读取指定英雄/分路的常规 OP.GG 符文（0ms 零网络）。
func lookupCachedRegularOPGGRunePerks(provider *championProvider, championID int64, position string) []int64 {
	if provider == nil || provider.cache == nil || championID <= 0 {
		return nil
	}
	champIDStr := strconv.FormatInt(championID, 10)
	upperPos := strings.ToUpper(normalizeCanonicalLane(position))
	v1Marker := "/champions/ranked/" + champIDStr + "/"
	c := provider.cache
	now := c.cacheNow()

	type candidate struct {
		key       string
		exactPos  bool
		fetchedAt time.Time
		data      []byte
	}
	var list []candidate
	c.mu.Lock()
	for key, entry := range c.entries {
		if len(entry.Data) == 0 || !now.Before(entry.StaleUntil) {
			continue
		}
		matched := false
		exactPos := false
		if strings.HasPrefix(key, "v3|opgg-detail|ranked|") {
			parts := strings.Split(key, "|")
			if len(parts) >= 8 && parts[4] == champIDStr {
				matched = true
				exactPos = upperPos != "" && strings.EqualFold(parts[5], upperPos)
			}
		} else if strings.HasPrefix(key, "v1|"+opggChampionHost+"|") && strings.Contains(key, v1Marker) {
			matched = true
			exactPos = upperPos != "" && strings.Contains(strings.ToUpper(key), "/"+upperPos)
		}
		if matched {
			list = append(list, candidate{
				key:       key,
				exactPos:  exactPos,
				fetchedAt: entry.FetchedAt,
				data:      append([]byte(nil), entry.Data...),
			})
		}
	}
	c.mu.Unlock()
	if len(list) == 0 {
		return nil
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].exactPos != list[j].exactPos {
			return list[i].exactPos
		}
		if !list[i].fetchedAt.Equal(list[j].fetchedAt) {
			return list[i].fetchedAt.After(list[j].fetchedAt)
		}
		return list[i].key < list[j].key
	})
	for _, cand := range list {
		var payload opggStructuredDetail
		if json.Unmarshal(cand.data, &payload) != nil {
			continue
		}
		for _, page := range payload.Data.RunePages {
			for _, build := range page.Builds {
				if len(build.PrimaryRuneIDs) == 4 && len(build.SecondaryRuneIDs) == 2 {
					perks := make([]int64, 0, 9)
					for _, id := range build.PrimaryRuneIDs {
						perks = append(perks, int64(id))
					}
					for _, id := range build.SecondaryRuneIDs {
						perks = append(perks, int64(id))
					}
					for _, id := range build.StatModIDs {
						perks = append(perks, int64(id))
					}
					return perks
				}
			}
		}
	}
	return nil
}

// buildTacticsItems 将 OP.GG 装备统计切片整理为前 limit 条标准出装项。
func buildTacticsItems(raw []opggMCPItemGroup, limit int) []tacticsItemRecommendation {
	if len(raw) == 0 || limit <= 0 {
		return nil
	}
	out := make([]tacticsItemRecommendation, 0, min(len(raw), limit))
	for _, item := range raw {
		ids := dedupePositiveIDs(item.IDs)
		if len(ids) == 0 {
			continue
		}
		var wr, pr float64
		if item.Play > 0 {
			wr = round1(float64(item.Win) * 100.0 / float64(item.Play))
		}
		if item.PickRate > 0 {
			pr = item.PickRate
			if pr <= 1.0 {
				pr *= 100.0
			}
			pr = round1(pr)
		}
		out = append(out, tacticsItemRecommendation{
			ItemIDs:  ids,
			WinRate:  wr,
			PickRate: pr,
			Games:    item.Play,
		})
		if len(out) >= limit {
			break
		}
	}
	return out
}

// overlayEnemyBootRules 结合敌方 5 人伤害/硬控特征，在鞋子列表中突出或补充铁板靴(3047)/水银之靴(3111)。
func overlayEnemyBootRules(boots []tacticsItemRecommendation, enemy draftTeamSideSummary) []tacticsItemRecommendation {
	result := append([]tacticsItemRecommendation(nil), boots...)
	promoteOrPrepend := func(itemID int64, tag, reason string) {
		for i := range result {
			if len(result[i].ItemIDs) == 1 && result[i].ItemIDs[0] == itemID {
				result[i].Tag = tag
				result[i].Reason = reason
				if i > 0 {
					promoted := result[i]
					result = append([]tacticsItemRecommendation{promoted}, append(result[:i], result[i+1:]...)...)
				}
				return
			}
		}
		result = append([]tacticsItemRecommendation{{
			ItemIDs: []int64{itemID},
			Tag:     tag,
			Reason:  reason,
		}}, result...)
	}
	if enemy.ChampionCount > 0 && enemy.Damage.Magic >= 65 && enemy.hardCCCount >= 2 {
		promoteOrPrepend(itemMercurysTreads, "防法伤/控", "敌方多法伤且硬控多")
	}
	if enemy.ChampionCount > 0 && enemy.Damage.Physical >= 78 {
		promoteOrPrepend(itemPlatedSteelcaps, "对抗重物伤", "敌方物理伤害偏高")
	}
	return result
}

// buildSituationalItems 根据我方英雄定位与敌方 5 人特征，生成重伤、打肉穿透及防突保命功能散件建议。
func buildSituationalItems(championID int64, position string, enemy draftTeamSideSummary) []tacticsItemRecommendation {
	if championID <= 0 || enemy.ChampionCount == 0 {
		return nil
	}
	prof, _ := championCombatProfileFor(championID)
	isTank := prof.Tank
	isAP := !isTank && prof.MagicPct >= 55
	isADC := !isTank && !isAP && (position == "adc" || championPrimaryLane(championID) == "adc")

	out := make([]tacticsItemRecommendation, 0, 4)

	// 敌方 >=2 强回复 → 按我方定位推荐对应重伤散件
	if enemy.HighHealCount >= 2 {
		switch {
		case isAP:
			out = append(out, tacticsItemRecommendation{
				ItemIDs: []int64{itemOblivionOrb},
				Tag:     "重伤",
				Reason:  "敌方强回复",
			})
		case isTank:
			out = append(out, tacticsItemRecommendation{
				ItemIDs: []int64{itemBrambleVest},
				Tag:     "重伤",
				Reason:  "敌方强回复",
			})
		default:
			out = append(out, tacticsItemRecommendation{
				ItemIDs: []int64{itemExecutionersCalling},
				Tag:     "重伤",
				Reason:  "敌方强回复",
			})
		}
	}

	// 敌方 >=2 重装前排 → 按我方定位推荐穿透 / 百分比装备
	if enemy.TankCount >= 2 && !isTank {
		if isAP {
			out = append(out, tacticsItemRecommendation{
				ItemIDs: []int64{itemLiandrysTorment, itemVoidStaff},
				Tag:     "打前排",
				Reason:  "敌方重装前排",
			})
		} else {
			out = append(out, tacticsItemRecommendation{
				ItemIDs: []int64{itemLordDominiksRegards, itemBladeOfRuinedKing},
				Tag:     "打前排",
				Reason:  "敌方重装前排",
			})
		}
	}

	// 敌方 >=2 突进高爆发 → 按我方定位推荐保命装
	if enemy.DiveCount >= 2 && !isTank {
		switch {
		case isAP:
			out = append(out, tacticsItemRecommendation{
				ItemIDs: []int64{itemZhonyasHourglass},
				Tag:     "保命",
				Reason:  "敌方多突进爆发",
			})
		case isADC:
			out = append(out, tacticsItemRecommendation{
				ItemIDs: []int64{itemGuardianAngel},
				Tag:     "保命",
				Reason:  "敌方多突进爆发",
			})
		default:
			if enemy.Damage.Magic >= 55 {
				out = append(out, tacticsItemRecommendation{
					ItemIDs: []int64{itemHexdrinker, itemSteraksGage},
					Tag:     "保命",
					Reason:  "敌方多法伤突进",
				})
			} else {
				out = append(out, tacticsItemRecommendation{
					ItemIDs: []int64{itemSteraksGage},
					Tag:     "保命",
					Reason:  "敌方多突进爆发",
				})
			}
		}
	}

	return out
}

// loadEnemyAbilitiesSafe 安全加载敌方英雄 Q/W/E/R 技能冷却：
// 客户端已连接时直接复用 loadChampionAbilitiesWithFallback；未连接时直接走 Data Dragon 兜底避免空客户端 panic。
func (a *app) loadEnemyAbilitiesSafe(ctx context.Context, enemyChampionID int64) []gameplayChampionAbility {
	if a == nil || enemyChampionID <= 0 {
		return nil
	}
	if client, _, err := a.gameplayClient(); err == nil && client != nil {
		if abilities, abErr := a.loadChampionAbilitiesWithFallback(ctx, client, enemyChampionID); abErr == nil && len(abilities) > 0 {
			return abilities
		}
	}
	provider := a.championDataProvider()
	key := ""
	if meta, err := provider.championMetadataByID(ctx, int(enemyChampionID)); err == nil && meta.Key != "" {
		key = meta.Key
	} else {
		key = championKeyForID(provider, enemyChampionID)
	}
	if key == "" {
		return nil
	}
	descriptions, err := provider.loadChampionAbilityDescriptions(withDDragonForegroundRequired(ctx), key)
	if err != nil {
		return nil
	}
	result := make([]gameplayChampionAbility, 0, 4)
	for _, slot := range []string{"Q", "W", "E", "R"} {
		desc, ok := descriptions[slot]
		if !ok {
			continue
		}
		result = append(result, gameplayChampionAbility{
			Slot:        slot,
			Name:        desc.Name,
			Description: desc.Description,
			IconPath:    "ddragon:" + desc.Path,
			Costs:       cloneNumbers(desc.Costs),
			Cooldowns:   cloneNumbers(desc.Cooldowns),
			Ranges:      cloneNumbers(desc.Ranges),
		})
	}
	return result
}

// ============================================================================
// 内置最新版本（26.24）改动检索与方向判定（与 backend/web/patch-notes.js 口径一致）
// ============================================================================

var (
	patchNumPattern       = regexp.MustCompile(`[-+]?\d+(?:\.\d+)?`)
	patchRefundPattern    = regexp.MustCompile(`冷却(?:时间)?(?:返还|缩减)`)
	patchLowerPattern     = regexp.MustCompile(`冷却|法力消耗|能量消耗|生命值消耗|消耗|花费|费用|价格|总价|施法时间|前摇|充能时间|重新装填时间|承受伤害|受到的?伤害|战斗状态计时器|脱离战斗计时器|脱战|^种子充能$`)
	patchAmbiguousPattern = regexp.MustCompile(`强化攻击次数|^攻击速度收益$|击飞|嘲讽|禁锢|晕眩`)
	patchPrevNerfPattern  = regexp.MustCompile(`在\d+\.\d+版本[^，。]*削弱后`)
	patchBuffIntroPattern = regexp.MustCompile(`加强|增强`)
)

// lookupLatestPatchChanges 从内置/本地最新版本的排位英雄改动节中检索我方与对位敌方改动摘要；无改动返回 nil。
func (a *app) lookupLatestPatchChanges(championID, enemyChampionID int64) []tacticsPatchChange {
	if championID <= 0 && enemyChampionID <= 0 {
		return nil
	}
	var docs []patchNoteDocument
	if a != nil {
		state := a.patchNotesState()
		state.mu.Lock()
		docs = append([]patchNoteDocument(nil), state.documents...)
		state.mu.Unlock()
	} else {
		docs, _ = decodePatchNotes(bundledPatchNotes)
	}
	if len(docs) == 0 {
		return nil
	}
	latest := docs[0]
	var champEntries []patchNoteEntry
	for _, section := range latest.Modes.Ranked.Sections {
		if section.ID == "champions" {
			champEntries = section.Entries
			break
		}
	}
	if len(champEntries) == 0 {
		return nil
	}
	findEntry := func(id int64) (patchNoteEntry, bool) {
		if id <= 0 {
			return patchNoteEntry{}, false
		}
		for _, entry := range champEntries {
			if entry.ChampionID == id {
				return entry, true
			}
		}
		return patchNoteEntry{}, false
	}

	var out []tacticsPatchChange
	if entry, ok := findEntry(championID); ok {
		out = append(out, buildTacticsPatchChange(latest.Version, "self", entry))
	}
	if enemyChampionID > 0 && enemyChampionID != championID {
		if entry, ok := findEntry(enemyChampionID); ok {
			out = append(out, buildTacticsPatchChange(latest.Version, "enemy", entry))
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func buildTacticsPatchChange(version, side string, entry patchNoteEntry) tacticsPatchChange {
	summary := make([]string, 0, 4)
	for idx, group := range entry.Groups {
		// 跳过首段背景说明，仅在无任何技能数值改动时才兜底引用首段简介。
		if idx == 0 && entry.ChampionID > 0 && group.Label == "" && allPatchLinesText(group.Lines) {
			continue
		}
		prefix := strings.TrimSpace(group.Label)
		for _, line := range group.Lines {
			var text string
			if line.Text != "" {
				text = strings.TrimSpace(line.Text)
			} else if line.K != "" {
				text = fmt.Sprintf("%s：%s → %s", strings.TrimSpace(line.K), strings.TrimSpace(line.From), strings.TrimSpace(line.To))
			}
			if text == "" {
				continue
			}
			if prefix != "" {
				text = prefix + " · " + text
			}
			summary = append(summary, text)
			if len(summary) >= 4 {
				break
			}
		}
		if len(summary) >= 4 {
			break
		}
	}
	if len(summary) == 0 && len(entry.Groups) > 0 && len(entry.Groups[0].Lines) > 0 {
		if intro := strings.TrimSpace(entry.Groups[0].Lines[0].Text); intro != "" {
			summary = append(summary, intro)
		}
	}
	return tacticsPatchChange{
		Version:      version,
		ChampionID:   entry.ChampionID,
		ChampionName: entry.Name,
		Side:         side,
		Direction:    classifyPatchEntryDirection(entry),
		Summary:      summary,
	}
}

func allPatchLinesText(lines []patchNoteLine) bool {
	if len(lines) == 0 {
		return false
	}
	for _, l := range lines {
		if l.Text == "" {
			return false
		}
	}
	return true
}

func extractPatchNumbers(raw string) []float64 {
	matches := patchNumPattern.FindAllString(raw, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([]float64, 0, len(matches))
	for _, m := range matches {
		if v, err := strconv.ParseFloat(m, 64); err == nil {
			out = append(out, v)
		}
	}
	return out
}

func classifyPatchLineDirection(line patchNoteLine) string {
	if line.Text != "" || line.From == "" || line.To == "" {
		return ""
	}
	from := extractPatchNumbers(line.From)
	to := extractPatchNumbers(line.To)
	if len(from) == 0 || len(from) != len(to) {
		return ""
	}
	up, down := false, false
	for i := range from {
		if to[i] > from[i] {
			up = true
		} else if to[i] < from[i] {
			down = true
		}
	}
	if up == down {
		return ""
	}
	key := line.K
	refund := patchRefundPattern.MatchString(key)
	lower := !refund && patchLowerPattern.MatchString(key)
	isSlowAmbiguous := strings.Contains(key, "减速") && !strings.Contains(key, "减速抗性")
	if !lower && !refund && (patchAmbiguousPattern.MatchString(key) || isSlowAmbiguous) {
		return ""
	}
	if up != lower {
		return "buff"
	}
	return "nerf"
}

func classifyPatchEntryDirection(entry patchNoteEntry) string {
	if entry.IsNew {
		return "adjust"
	}
	dirSet := map[string]bool{}
	for i, group := range entry.Groups {
		if i == 0 && entry.ChampionID > 0 && group.Label == "" && allPatchLinesText(group.Lines) {
			continue
		}
		for _, line := range group.Lines {
			if d := classifyPatchLineDirection(line); d != "" {
				dirSet[d] = true
				continue
			}
			if line.Text == "" && line.From != "" && line.To != "" {
				a := extractPatchNumbers(line.From)
				b := extractPatchNumbers(line.To)
				if len(a) > 0 && len(a) == len(b) {
					up, down := false, false
					for idx := range a {
						if b[idx] > a[idx] {
							up = true
						} else if b[idx] < a[idx] {
							down = true
						}
					}
					if up && down {
						dirSet["buff"] = true
						dirSet["nerf"] = true
					}
				}
			}
		}
	}
	if len(dirSet) == 1 {
		for d := range dirSet {
			return d
		}
	}
	if len(dirSet) > 1 {
		var introParts []string
		for _, group := range entry.Groups {
			if group.Label != "" {
				continue
			}
			for _, line := range group.Lines {
				if line.Text != "" {
					introParts = append(introParts, patchPrevNerfPattern.ReplaceAllString(line.Text, " "))
				}
			}
		}
		intro := strings.Join(introParts, " ")
		nerf := strings.Contains(intro, "削弱")
		buff := patchBuffIntroPattern.MatchString(intro)
		if nerf != buff {
			if nerf {
				return "nerf"
			}
			return "buff"
		}
	}
	return "adjust"
}

// ============================================================================
// 通用参数解析与数值工具函数
// ============================================================================

func parseOptionalChampionID(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 0 || id > 1000000 {
		return 0, errors.New("invalid champion id")
	}
	return id, nil
}

func parseChampionIDList(raw string, maxCount int) ([]int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	if len(parts) > maxCount {
		return nil, errors.New("too many champion ids")
	}
	ids := make([]int64, 0, len(parts))
	seen := make(map[int64]bool, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		id, err := strconv.ParseInt(trimmed, 10, 64)
		if err != nil || id < 0 || id > 1000000 {
			return nil, errors.New("invalid champion id in list")
		}
		if id == 0 || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, nil
}

func dedupePositiveIDs(ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	out := make([]int64, 0, len(ids))
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func bayesianDelta(winRatePct float64, games int, priorWeight float64) float64 {
	if games <= 0 || priorWeight <= 0 {
		return 0
	}
	return (winRatePct - 50.0) * float64(games) / (float64(games) + priorWeight)
}

func resolveOPGGWinRatePct(win, play int, rawRate float64) float64 {
	if play > 0 && win >= 0 && win <= play {
		return float64(win) * 100.0 / float64(play)
	}
	if rawRate > 0 && rawRate <= 1.0 {
		return rawRate * 100.0
	}
	return rawRate
}

func clampFloat(v, minV, maxV float64) float64 {
	if v < minV {
		return minV
	}
	if v > maxV {
		return maxV
	}
	return v
}

func championDisplayName(provider *championProvider, championID int64) string {
	if provider != nil && championID > 0 {
		provider.mu.Lock()
		name := provider.championMeta[int(championID)].NameZH
		provider.mu.Unlock()
		if name != "" {
			return name
		}
	}
	if name := bundledChampionNames()[championID]; name != "" {
		return name
	}
	if key := bundledChampionDataDragonKeys[championID]; key != "" {
		return key
	}
	return strconv.FormatInt(championID, 10)
}

func championKeyForID(provider *championProvider, championID int64) string {
	if key, ok := bundledChampionDataDragonKeys[championID]; ok && key != "" {
		return key
	}
	if provider != nil && championID > 0 {
		provider.mu.Lock()
		key := provider.championMeta[int(championID)].Key
		provider.mu.Unlock()
		if key != "" {
			return key
		}
	}
	return ""
}

package main

import (
	"container/list"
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
	// championIDCassiopeia 魔蛇之拥 卡西奥佩娅（被动禁止购买任何鞋类装备）。
	championIDCassiopeia int64 = 69
	// tacticsMinEnemiesForBootRule 敌方已知英雄不少于 3 个时才附加护甲鞋/水银靴针对建议。
	tacticsMinEnemiesForBootRule = 3
	// tacticsMinSkillGames 战术页对位/常规技能加点参与排序的最低样本量（R343 P8）。
	tacticsMinSkillGames = 30
	// tacticsMinMatchupGames 战术页对位胜率用于下优劣/均势结论的最低样本量（R345 P11-2）。
	tacticsMinMatchupGames = 30
	// tacticsMinDefensiveBootGames 护甲鞋/水银靴在真实出装中达到该样本量才允许提到第 1（R345 P11-3）。
	tacticsMinDefensiveBootGames = 30
	// tacticsMinDefensiveBootPickRate 护甲鞋/水银靴在真实出装中达到该选用率百分比（5%）才允许提到第 1（R345 P11-3）。
	tacticsMinDefensiveBootPickRate = 5.0
	// tacticsMinRealDamageGames 阵容伤害比例采纳本机缓存玩家真实战绩伤害的最低有效对局场次（R345 P11-5）。
	tacticsMinRealDamageGames = 5
	// tacticsMaxRealDamageGames 统计玩家真实战绩伤害时最多取最近 20 场有效对局。
	tacticsMaxRealDamageGames = 20
	// tacticsSupportDamageWeight 回退固定表计算阵容伤害比例时的辅助位置权重，主力位置权重为 1.0（R345 P11-5）。
	tacticsSupportDamageWeight = 0.45
	// tacticsMinBuildGames 战术页出门装、鞋子、核心装与召唤师技能禁止个位数场次的最低正常样本量（R343 P8）。
	tacticsMinBuildGames = 10
	// tacticsPreferredBuildGames 战术页出装与召唤师技能优先采纳的充足样本门槛。
	tacticsPreferredBuildGames = 30

	// 针对装与鞋子标准装备 ID（与 Data Dragon / 客户端装备库一致）。
	itemPlatedSteelcaps     int64 = 3047 // 铁板靴
	itemMercurysTreads      int64 = 3111 // 水银之靴
	itemExecutionersCalling int64 = 3123 // 死刑宣告（AD 重伤）
	itemMortalReminder      int64 = 3033 // 凡性的提醒（AD 重伤/穿甲）
	itemChempunkChainsword  int64 = 6609 // 炼金朋克链锯剑（战士重伤）
	itemOblivionOrb         int64 = 3916 // 湮灭宝珠（AP 重伤）
	itemMorellonomicon      int64 = 3165 // 莫雷洛秘典（AP 重伤）
	itemBrambleVest         int64 = 3076 // 荆棘背心（坦克重伤）
	itemThornmail           int64 = 3075 // 荆棘之甲（坦克重伤）
	itemLiandrysTorment     int64 = 6653 // 兰德里的折磨（AP 打肉）
	itemVoidStaff           int64 = 3135 // 虚空之杖（AP 法穿）
	itemCryptbloom          int64 = 3137 // 蜕生（AP 法穿）
	itemRiftmaker           int64 = 4633 // 峡谷制造者（AP 持续打肉）
	itemLordDominiksRegards int64 = 3036 // 多米尼克领主的致意（AD 穿甲打肉）
	itemBladeOfRuinedKing   int64 = 3153 // 破败王者之刃（AD 百分比打肉）
	itemSeryldasGrudge      int64 = 6694 // 赛瑞尔达的怨恨（AD 穿透打肉）
	itemBlackCleaver        int64 = 3071 // 黑色切割者（AD 破甲打肉）
	itemKrakenSlayer        int64 = 6672 // 海妖杀手（AD 打肉）
	itemZhonyasHourglass    int64 = 3157 // 中娅沙漏（AP 保命）
	itemBansheesVeil        int64 = 3102 // 女妖面纱（AP 魔抗保命）
	itemSteraksGage         int64 = 3053 // 斯特拉克的挑战护手（战士保命）
	itemHexdrinker          int64 = 3155 // 饮魔刀（AD 防法伤爆发）
	itemMawOfMalmortius     int64 = 3156 // 玛莫提乌斯之噬（AD 魔抗保命）
	itemGuardianAngel       int64 = 3026 // 守护天使（AD 保命）
	itemImmortalShieldbow   int64 = 6673 // 不朽盾弓（射手保命）
	itemEdgeOfNight         int64 = 3814 // 夜之锋刃（刺客保命）
	itemDeathsDance         int64 = 6333 // 死亡之舞（战士保命）
	itemMercurialScimitar   int64 = 3139 // 水银弯刀（AD 解控保命）
	itemMikaelsBlessing     int64 = 3222 // 米凯尔的祝福（软辅解控保命）
	itemLocketOfIronSolari  int64 = 3190 // 钢铁烈阳之匣（辅助护盾保命）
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

// championCombatProfileFor 返回指定英雄的伤害与机制画像；未收录英雄返回空画像与 ok=false，绝不以 50/50 混入比例计算。
func championCombatProfileFor(championID int64) (championCombatProfile, bool) {
	if prof, ok := championCombatProfiles[championID]; ok {
		return prof, true
	}
	return championCombatProfile{}, false
}

// teamDamageMember 表示单侧阵容中用于计算伤害占比与机制统计的一名成员。
type teamDamageMember struct {
	ChampionID int64
	PlayerRef  string
	Position   string
}

// playerChampionRealDamage 记录某名玩家使用某英雄在最近本机缓存对局中的场均真实三类伤害。
type playerChampionRealDamage struct {
	PhysicalAvg float64
	MagicAvg    float64
	TrueAvg     float64
	Games       int
}

func (d playerChampionRealDamage) totalAvg() float64 {
	return d.PhysicalAvg + d.MagicAvg + d.TrueAvg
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
	return analyzeTeamCompWithMembers(buildTeamDamageMembers(allyIDs, 0, "", nil), buildTeamDamageMembers(enemyIDs, 0, "", nil), nil)
}

// analyzeTeamCompForApp 结合本机实时对局快照与已下载战绩缓存执行 5v5 伤害构成横评（零额外网络请求）：
// 1) 优先从本机已下载缓存的战绩中读取该玩家该英雄最近对局的真实物理/法术/真实伤害（>= 5 场且字段存在），按实际总伤害占比加权；
// 2) 没有足够真实战绩时回退内置固定表，并按位置降低辅助（support）权重（0.45 vs 主力 1.0）；
// 3) 未收录于固定表且无真实战绩的英雄直接跳过，不按 50/50 稀释比例。
func (a *app) analyzeTeamCompForApp(championID, enemyChampionID int64, position string, allyIDs, enemyIDs []int64) draftTeamAnalysis {
	allySnap, enemySnap := a.snapshotLiveTeamDamageHints()
	allyMembers := buildTeamDamageMembers(allyIDs, championID, position, allySnap)
	if a != nil && championID > 0 {
		a.mu.RLock()
		selfPUUID := strings.TrimSpace(a.summoner.PUUID)
		a.mu.RUnlock()
		if selfPUUID != "" {
			for i := range allyMembers {
				if allyMembers[i].ChampionID == championID && allyMembers[i].PlayerRef == "" {
					allyMembers[i].PlayerRef = selfPUUID
				}
			}
		}
	}
	enemyMembers := buildTeamDamageMembers(enemyIDs, enemyChampionID, position, enemySnap)
	var lookup func(string, int64) (playerChampionRealDamage, bool)
	if a != nil {
		// R346 P6：单次请求只扫描缓存一遍，同时批量统计本场全部 10 名（或所有给定）玩家的真实伤害占比。
		targets := make([]cachedDamageLookupTarget, 0, len(allyMembers)+len(enemyMembers))
		for _, m := range allyMembers {
			if ref := strings.TrimSpace(m.PlayerRef); ref != "" && m.ChampionID > 0 {
				targets = append(targets, cachedDamageLookupTarget{PlayerRef: ref, ChampionID: m.ChampionID})
			}
		}
		for _, m := range enemyMembers {
			if ref := strings.TrimSpace(m.PlayerRef); ref != "" && m.ChampionID > 0 {
				targets = append(targets, cachedDamageLookupTarget{PlayerRef: ref, ChampionID: m.ChampionID})
			}
		}
		batched := a.batchLookupCachedPlayersChampionDamage(targets)
		lookup = func(playerRef string, champID int64) (playerChampionRealDamage, bool) {
			key := cachedDamageLookupKey{
				playerRefLower: strings.ToLower(strings.TrimSpace(playerRef)),
				championID:     champID,
			}
			val, ok := batched[key]
			return val, ok
		}
	}
	return analyzeTeamCompWithMembers(allyMembers, enemyMembers, lookup)
}

func analyzeTeamCompWithMembers(allyMembers, enemyMembers []teamDamageMember, realLookup func(string, int64) (playerChampionRealDamage, bool)) draftTeamAnalysis {
	ally := summarizeTeamSideWithMembers(allyMembers, realLookup)
	enemy := summarizeTeamSideWithMembers(enemyMembers, realLookup)
	tips := make([]string, 0, 5)
	if enemy.ChampionCount > 0 {
		// R343 P11-1：仅在敌方已知英雄不少于 3 个时才给出护甲鞋/水银靴针对提示，避免开局 1~2 人误导。
		if enemy.ChampionCount >= tacticsMinEnemiesForBootRule {
			if enemy.Damage.Physical >= 78 {
				tips = append(tips, "宜护甲鞋")
			}
			if enemy.Damage.Magic >= 65 && enemy.hardCCCount >= 2 {
				tips = append(tips, "宜水银靴")
			}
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

type liveDamagePlayerHint struct {
	PlayerRef string
	Position  string
}

// snapshotLiveTeamDamageHints 纯内存读取最近一次对局/选人快照中我方与敌方各英雄对应的玩家 PUUID 与分路。
func (a *app) snapshotLiveTeamDamageHints() (map[int64]liveDamagePlayerHint, map[int64]liveDamagePlayerHint) {
	if a == nil {
		return nil, nil
	}
	a.liveSnapshots.mu.Lock()
	players := append([]gameplayLivePlayer(nil), a.liveSnapshots.response.Players...)
	a.liveSnapshots.mu.Unlock()
	if len(players) == 0 {
		return nil, nil
	}
	ally := make(map[int64]liveDamagePlayerHint, 5)
	enemy := make(map[int64]liveDamagePlayerHint, 5)
	for _, pl := range players {
		cid := pl.ChampionID
		if cid <= 0 {
			cid = pl.ChampionPickIntent
		}
		if cid <= 0 {
			continue
		}
		pos := normalizeCanonicalLane(pl.Position)
		if pos == "" {
			pos = normalizeCanonicalLane(pl.InferredPosition)
		}
		hint := liveDamagePlayerHint{
			PlayerRef: strings.TrimSpace(pl.PlayerRef),
			Position:  pos,
		}
		if pl.IsAlly {
			ally[cid] = hint
		} else {
			enemy[cid] = hint
		}
	}
	return ally, enemy
}

func buildTeamDamageMembers(rawIDs []int64, anchorID int64, anchorPos string, hints map[int64]liveDamagePlayerHint) []teamDamageMember {
	ids := dedupePositiveIDs(rawIDs)
	if len(ids) == 0 {
		return nil
	}
	inferred := inferTeamMemberLanes(ids, anchorID, normalizeCanonicalLane(anchorPos))
	members := make([]teamDamageMember, 0, len(ids))
	for _, id := range ids {
		m := teamDamageMember{ChampionID: id}
		if h, ok := hints[id]; ok {
			m.PlayerRef = h.PlayerRef
			m.Position = h.Position
		}
		if m.Position == "" && id == anchorID && anchorPos != "" {
			m.Position = normalizeCanonicalLane(anchorPos)
		}
		if m.Position == "" {
			m.Position = inferred[id]
		}
		members = append(members, m)
	}
	return members
}

const (
	// cachedMatchDamageIndexMax 限制本机已解析对局伤害小索引的容量上限，防止长期运行内存无限增长。
	cachedMatchDamageIndexMax = 2048
)

// cachedDamageLookupTarget 描述单次批量查询需要统计真实伤害的一名玩家与对应英雄。
type cachedDamageLookupTarget struct {
	PlayerRef  string
	ChampionID int64
}

type cachedDamageLookupKey struct {
	playerRefLower string
	championID     int64
}

// cachedMatchDamageEntry 为单场已缓存对局中单名参与者的极简伤害索引记录，
// 避免在 5v5 阵容分析时反复对同一场对局执行 json.Unmarshal。
type cachedMatchDamageEntry struct {
	playerRef  string
	championID int64
	physical   int
	magic      int
	trueDmg    int
	valid      bool
}

type cachedMatchDamageRecord struct {
	gameID         int64
	createdAt      int64
	duration       int64
	earlySurrender bool
	entries        []cachedMatchDamageEntry
}

// cachedMatchDamageFingerprint 以 O(1) 轻量指纹校验缓存条目是否被刷新或覆写，避免全量扫字节。
type cachedMatchDamageFingerprint struct {
	dataLen    int
	complete   bool
	hash       string
	fetchedAt  time.Time
	sampleHash uint64
}

type cachedMatchDamageIndexNode struct {
	scope       string
	key         string
	fingerprint cachedMatchDamageFingerprint
	record      cachedMatchDamageRecord
	lastSeenGen uint64
}

type cachedMatchDamageIndex struct {
	mu      sync.Mutex
	maxSize int
	gen     uint64
	total   int
	order   *list.List
	byScope map[string]map[string]*list.Element
}

func newCachedMatchDamageIndex(maxSize int) *cachedMatchDamageIndex {
	if maxSize <= 0 {
		maxSize = cachedMatchDamageIndexMax
	}
	return &cachedMatchDamageIndex{
		maxSize: maxSize,
		order:   list.New(),
		byScope: make(map[string]map[string]*list.Element, 8),
	}
}

var globalCachedMatchDamageIndex = newCachedMatchDamageIndex(cachedMatchDamageIndexMax)

func cachedMatchDamageScopeKey(prefix string, ptr any) string {
	return fmt.Sprintf("%s:%p", prefix, ptr)
}

// fastMatchJSONSampleFingerprint 对未完成或无外部哈希的对局 JSON 做 O(1) 极简首尾抽样，
// 完整不可变条目（complete=true 或已有 env.Hash）直接跳过字节读取，避免热路径额外开销。
func fastMatchJSONSampleFingerprint(raw []byte) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	n := len(raw)
	h := uint64(offset64) ^ uint64(n)
	h *= prime64
	if n == 0 {
		return h
	}
	// 仅抽样首 8 字节与尾 8 字节（最多 16 字节），O(1) 零分配。
	head := min(8, n)
	for i := 0; i < head; i++ {
		h ^= uint64(raw[i])
		h *= prime64
	}
	if n > 8 {
		start := max(head, n-8)
		for i := start; i < n; i++ {
			h ^= uint64(raw[i])
			h *= prime64
		}
	}
	return h
}

func (idx *cachedMatchDamageIndex) len() int {
	idx.mu.Lock()
	n := idx.total
	idx.mu.Unlock()
	return n
}

func (idx *cachedMatchDamageIndex) hasKey(scope, key string) bool {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	scopeMap := idx.byScope[scope]
	if scopeMap == nil {
		return false
	}
	_, ok := scopeMap[key]
	return ok
}

func (idx *cachedMatchDamageIndex) put(scope, key string, fp cachedMatchDamageFingerprint, rec cachedMatchDamageRecord) {
	idx.mu.Lock()
	idx.putLocked(scope, key, fp, rec, 0)
	idx.mu.Unlock()
}

func (idx *cachedMatchDamageIndex) putLocked(scope, key string, fp cachedMatchDamageFingerprint, rec cachedMatchDamageRecord, scanGen uint64) {
	scopeMap := idx.byScope[scope]
	if scopeMap == nil {
		scopeMap = make(map[string]*list.Element, 64)
		idx.byScope[scope] = scopeMap
	}
	if elem := scopeMap[key]; elem != nil {
		node := elem.Value.(*cachedMatchDamageIndexNode)
		node.fingerprint = fp
		node.record = rec
		if scanGen > 0 {
			node.lastSeenGen = scanGen
		}
		idx.order.MoveToFront(elem)
		return
	}
	node := &cachedMatchDamageIndexNode{
		scope:       scope,
		key:         key,
		fingerprint: fp,
		record:      rec,
		lastSeenGen: scanGen,
	}
	elem := idx.order.PushFront(node)
	scopeMap[key] = elem
	idx.total++
	for idx.total > idx.maxSize {
		back := idx.order.Back()
		if back == nil {
			break
		}
		evicted := back.Value.(*cachedMatchDamageIndexNode)
		idx.removeLocked(back, evicted)
	}
}

func (idx *cachedMatchDamageIndex) purgeUnseenLocked(scope string, scanGen uint64) {
	scopeMap := idx.byScope[scope]
	if len(scopeMap) == 0 {
		return
	}
	for k, elem := range scopeMap {
		if elem == nil {
			delete(scopeMap, k)
			continue
		}
		node := elem.Value.(*cachedMatchDamageIndexNode)
		if node.lastSeenGen != scanGen {
			idx.removeLocked(elem, node)
		}
	}
	if len(scopeMap) == 0 {
		delete(idx.byScope, scope)
	}
}

func (idx *cachedMatchDamageIndex) removeLocked(elem *list.Element, node *cachedMatchDamageIndexNode) {
	idx.order.Remove(elem)
	if scopeMap := idx.byScope[node.scope]; scopeMap != nil {
		if _, exists := scopeMap[node.key]; exists {
			delete(scopeMap, node.key)
			idx.total--
		}
		if len(scopeMap) == 0 {
			delete(idx.byScope, node.scope)
		}
	}
}

type rawDamageCacheSnapshot struct {
	key  string
	data []byte
	fp   cachedMatchDamageFingerprint
}

// resolveScopeBatch 一次性在单把锁内批量命中该缓存域的小索引，仅对未命中条目在锁外反序列化 JSON，
// 随后一次性写回并同步清理该域已被上游缓存淘汰的旧键，确保热路径零重复加锁与零重复解析。
func (idx *cachedMatchDamageIndex) resolveScopeBatch(scope string, snaps []rawDamageCacheSnapshot, onRecord func(cachedMatchDamageRecord)) {
	type missItem struct {
		key string
		fp  cachedMatchDamageFingerprint
		rec cachedMatchDamageRecord
	}

	idx.mu.Lock()
	idx.gen++
	scanGen := idx.gen
	scopeMap := idx.byScope[scope]
	if len(snaps) == 0 {
		if len(scopeMap) > 0 {
			idx.purgeUnseenLocked(scope, scanGen)
		}
		idx.mu.Unlock()
		return
	}

	hits := make([]cachedMatchDamageRecord, 0, len(snaps))
	var misses []int
	touchedInScope := 0
	for i := range snaps {
		if scopeMap != nil {
			if elem := scopeMap[snaps[i].key]; elem != nil {
				node := elem.Value.(*cachedMatchDamageIndexNode)
				if node.fingerprint == snaps[i].fp {
					if node.lastSeenGen != scanGen {
						node.lastSeenGen = scanGen
						touchedInScope++
					}
					hits = append(hits, node.record)
					continue
				}
			}
		}
		misses = append(misses, i)
	}
	// 全量命中且域内没有多余旧键时直接释放锁，省去二次加锁与淘汰扫描。
	if len(misses) == 0 {
		if scopeMap != nil && touchedInScope < len(scopeMap) {
			idx.purgeUnseenLocked(scope, scanGen)
		}
		idx.mu.Unlock()
		for i := range hits {
			onRecord(hits[i])
		}
		return
	}
	idx.mu.Unlock()

	for i := range hits {
		onRecord(hits[i])
	}

	parsed := make([]missItem, len(misses))
	for i, snapIdx := range misses {
		s := snaps[snapIdx]
		rec := parseRawMatchJSONToDamageRecord(s.data)
		parsed[i] = missItem{key: s.key, fp: s.fp, rec: rec}
		onRecord(rec)
	}

	idx.mu.Lock()
	for i := range parsed {
		idx.putLocked(scope, parsed[i].key, parsed[i].fp, parsed[i].rec, scanGen)
	}
	idx.purgeUnseenLocked(scope, scanGen)
	idx.mu.Unlock()
}

// parseRawMatchJSONToDamageRecord 将原始对局 JSON（兼容 SGP/Riot MatchInfo、LCU lcuGame 与 Riot Match-V5）
// 一次性解析为极简伤害记录结构，供单遍扫描与小索引复用。
func parseRawMatchJSONToDamageRecord(raw []byte) cachedMatchDamageRecord {
	if len(raw) == 0 {
		return cachedMatchDamageRecord{}
	}
	var payload struct {
		GameID                    int64 `json:"gameId"`
		GameCreation              int64 `json:"gameCreation"`
		GameDuration              int64 `json:"gameDuration"`
		GameEndTimestamp          int64 `json:"gameEndTimestamp"`
		GameEndedInEarlySurrender bool  `json:"gameEndedInEarlySurrender"`
		ParticipantIdentities     []struct {
			ParticipantID int64 `json:"participantId"`
			Player        struct {
				PUUID string `json:"puuid"`
			} `json:"player"`
		} `json:"participantIdentities"`
		Participants []struct {
			ParticipantID                  int64  `json:"participantId"`
			PUUID                          string `json:"puuid"`
			ChampionID                     int64  `json:"championId"`
			GameEndedInEarlySurrender      bool   `json:"gameEndedInEarlySurrender"`
			PhysicalDamageDealtToChampions *int   `json:"physicalDamageDealtToChampions"`
			MagicDamageDealtToChampions    *int   `json:"magicDamageDealtToChampions"`
			TrueDamageDealtToChampions     *int   `json:"trueDamageDealtToChampions"`
			Stats                          *struct {
				GameEndedInEarlySurrender      bool `json:"gameEndedInEarlySurrender"`
				PhysicalDamageDealtToChampions *int `json:"physicalDamageDealtToChampions"`
				MagicDamageDealtToChampions    *int `json:"magicDamageDealtToChampions"`
				TrueDamageDealtToChampions     *int `json:"trueDamageDealtToChampions"`
			} `json:"stats"`
		} `json:"participants"`
		Info *struct {
			GameID           int64 `json:"gameId"`
			GameCreation     int64 `json:"gameCreation"`
			GameDuration     int64 `json:"gameDuration"`
			GameEndTimestamp int64 `json:"gameEndTimestamp"`
			Participants     []struct {
				PUUID                          string `json:"puuid"`
				ChampionID                     int64  `json:"championId"`
				GameEndedInEarlySurrender      bool   `json:"gameEndedInEarlySurrender"`
				PhysicalDamageDealtToChampions *int   `json:"physicalDamageDealtToChampions"`
				MagicDamageDealtToChampions    *int   `json:"magicDamageDealtToChampions"`
				TrueDamageDealtToChampions     *int   `json:"trueDamageDealtToChampions"`
			} `json:"participants"`
		} `json:"info"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return cachedMatchDamageRecord{}
	}

	buildEntry := func(pRef string, cid int64, phys, magic, trueDmg *int) (cachedMatchDamageEntry, bool) {
		ref := strings.ToLower(strings.TrimSpace(pRef))
		if ref == "" || cid <= 0 {
			return cachedMatchDamageEntry{}, false
		}
		if phys == nil || magic == nil || trueDmg == nil {
			return cachedMatchDamageEntry{playerRef: ref, championID: cid, valid: false}, true
		}
		p, m, td := *phys, *magic, *trueDmg
		valid := p >= 0 && m >= 0 && td >= 0 && p+m+td > 0
		return cachedMatchDamageEntry{
			playerRef:  ref,
			championID: cid,
			physical:   p,
			magic:      m,
			trueDmg:    td,
			valid:      valid,
		}, true
	}

	if payload.Info != nil && len(payload.Info.Participants) > 0 {
		dur := payload.Info.GameDuration
		if payload.Info.GameEndTimestamp == 0 && dur > 20000 {
			dur /= 1000
		}
		earlyAny := false
		for _, part := range payload.Info.Participants {
			if part.GameEndedInEarlySurrender {
				earlyAny = true
				break
			}
		}
		rec := cachedMatchDamageRecord{
			gameID:         payload.Info.GameID,
			createdAt:      payload.Info.GameCreation,
			duration:       dur,
			earlySurrender: earlyAny,
		}
		if earlyAny || (dur > 0 && dur < remakeFallbackMaxDurationSeconds) {
			return rec
		}
		seenPair := make(map[cachedDamageLookupKey]struct{}, len(payload.Info.Participants))
		entries := make([]cachedMatchDamageEntry, 0, len(payload.Info.Participants))
		for _, part := range payload.Info.Participants {
			entry, ok := buildEntry(part.PUUID, part.ChampionID, part.PhysicalDamageDealtToChampions, part.MagicDamageDealtToChampions, part.TrueDamageDealtToChampions)
			if !ok {
				continue
			}
			pair := cachedDamageLookupKey{playerRefLower: entry.playerRef, championID: entry.championID}
			if _, dup := seenPair[pair]; dup {
				continue
			}
			seenPair[pair] = struct{}{}
			entries = append(entries, entry)
		}
		rec.entries = entries
		return rec
	}

	if len(payload.Participants) == 0 {
		return cachedMatchDamageRecord{}
	}
	idToPUUID := make(map[int64]string, len(payload.ParticipantIdentities))
	for _, ident := range payload.ParticipantIdentities {
		if ident.ParticipantID > 0 && strings.TrimSpace(ident.Player.PUUID) != "" {
			idToPUUID[ident.ParticipantID] = strings.TrimSpace(ident.Player.PUUID)
		}
	}
	dur := payload.GameDuration
	if payload.GameEndTimestamp == 0 && dur > 20000 {
		dur /= 1000
	}
	earlyAny := payload.GameEndedInEarlySurrender
	for _, part := range payload.Participants {
		if part.GameEndedInEarlySurrender || (part.Stats != nil && part.Stats.GameEndedInEarlySurrender) {
			earlyAny = true
			break
		}
	}
	rec := cachedMatchDamageRecord{
		gameID:         payload.GameID,
		createdAt:      payload.GameCreation,
		duration:       dur,
		earlySurrender: earlyAny,
	}
	if earlyAny || (dur > 0 && dur < remakeFallbackMaxDurationSeconds) {
		return rec
	}
	seenPair := make(map[cachedDamageLookupKey]struct{}, len(payload.Participants))
	entries := make([]cachedMatchDamageEntry, 0, len(payload.Participants))
	for _, part := range payload.Participants {
		pRef := strings.TrimSpace(part.PUUID)
		if pRef == "" && part.ParticipantID > 0 {
			pRef = idToPUUID[part.ParticipantID]
		}
		phys, magic, trueDmg := part.PhysicalDamageDealtToChampions, part.MagicDamageDealtToChampions, part.TrueDamageDealtToChampions
		if phys == nil && magic == nil && trueDmg == nil && part.Stats != nil {
			phys = part.Stats.PhysicalDamageDealtToChampions
			magic = part.Stats.MagicDamageDealtToChampions
			trueDmg = part.Stats.TrueDamageDealtToChampions
		}
		entry, ok := buildEntry(pRef, part.ChampionID, phys, magic, trueDmg)
		if !ok {
			continue
		}
		pair := cachedDamageLookupKey{playerRefLower: entry.playerRef, championID: entry.championID}
		if _, dup := seenPair[pair]; dup {
			continue
		}
		seenPair[pair] = struct{}{}
		entries = append(entries, entry)
	}
	rec.entries = entries
	return rec
}

// batchLookupCachedPlayersChampionDamage 纯本机单遍扫描已下载战绩缓存（historyGames、riot.matchCache 与 riot.matchDisk），
// 借助有上限小索引（globalCachedMatchDamageIndex）同时统计所有目标玩家的真实物理/法术/真实伤害占比；
// 同一场对局绝不重复反序列化 JSON，并随上游缓存淘汰/刷新自动清理小索引，绝不发起任何网络请求。
func (a *app) batchLookupCachedPlayersChampionDamage(targets []cachedDamageLookupTarget) map[cachedDamageLookupKey]playerChampionRealDamage {
	if a == nil || len(targets) == 0 {
		return nil
	}
	type cachedDamageSample struct {
		gameID    int64
		createdAt int64
		phys      int
		magic     int
		trueDmg   int
	}
	type targetAccumulator struct {
		key     cachedDamageLookupKey
		samples []cachedDamageSample // 按 (createdAt desc, gameID desc) 降序维护，最多保留 tacticsMaxRealDamageGames 条
	}
	sampleBetter := func(a, b cachedDamageSample) bool {
		if a.createdAt != b.createdAt {
			return a.createdAt > b.createdAt
		}
		return a.gameID > b.gameID
	}
	addTopSample := func(acc *targetAccumulator, cand cachedDamageSample) {
		n := len(acc.samples)
		if n >= tacticsMaxRealDamageGames && !sampleBetter(cand, acc.samples[n-1]) {
			return
		}
		if cand.gameID > 0 {
			for i := 0; i < n; i++ {
				if acc.samples[i].gameID == cand.gameID {
					return
				}
			}
		}
		// 找到插入位置（保持相同 createdAt/gameID 时的稳定顺序）。
		pos := n
		for pos > 0 && sampleBetter(cand, acc.samples[pos-1]) {
			pos--
		}
		if n < tacticsMaxRealDamageGames {
			acc.samples = append(acc.samples, cachedDamageSample{})
			copy(acc.samples[pos+1:], acc.samples[pos:n])
			acc.samples[pos] = cand
		} else {
			copy(acc.samples[pos+1:], acc.samples[pos:tacticsMaxRealDamageGames-1])
			acc.samples[pos] = cand
		}
	}

	accumulators := make(map[cachedDamageLookupKey]*targetAccumulator, len(targets))
	byChamp := make(map[int64][]*targetAccumulator, len(targets))
	for _, t := range targets {
		ref := strings.ToLower(strings.TrimSpace(t.PlayerRef))
		if ref == "" || t.ChampionID <= 0 {
			continue
		}
		key := cachedDamageLookupKey{playerRefLower: ref, championID: t.ChampionID}
		if _, exists := accumulators[key]; !exists {
			acc := &targetAccumulator{
				key:     key,
				samples: make([]cachedDamageSample, 0, tacticsMaxRealDamageGames),
			}
			accumulators[key] = acc
			byChamp[t.ChampionID] = append(byChamp[t.ChampionID], acc)
		}
	}
	if len(accumulators) == 0 {
		return nil
	}

	consumeRecord := func(rec cachedMatchDamageRecord) {
		if rec.earlySurrender || (rec.duration > 0 && rec.duration < remakeFallbackMaxDurationSeconds) || len(rec.entries) == 0 {
			return
		}
		for i := range rec.entries {
			entry := &rec.entries[i]
			if !entry.valid {
				continue
			}
			cands := byChamp[entry.championID]
			if len(cands) == 0 {
				continue
			}
			for _, acc := range cands {
				if acc.key.playerRefLower != entry.playerRef {
					continue
				}
				addTopSample(acc, cachedDamageSample{
					gameID:    rec.gameID,
					createdAt: rec.createdAt,
					phys:      entry.physical,
					magic:     entry.magic,
					trueDmg:   entry.trueDmg,
				})
				break
			}
		}
	}

	scanHistoryCache := func(cache *historyGameCache) {
		if cache == nil {
			return
		}
		scope := cachedMatchDamageScopeKey("hist", cache)

		cache.mu.Lock()
		snaps := make([]rawDamageCacheSnapshot, 0, len(cache.entries))
		for k, elem := range cache.entries {
			val := elem.Value.(historyGameValue)
			if len(val.data) > 0 {
				key := val.key
				if key == "" {
					key = k
				}
				fp := cachedMatchDamageFingerprint{
					dataLen:  len(val.data),
					complete: val.complete,
				}
				// 已完成条目的字节在 historyGameCache 中不可变，仅对未完成条目抽样首尾字节检测刷新。
				if !val.complete {
					fp.sampleHash = fastMatchJSONSampleFingerprint(val.data)
				}
				snaps = append(snaps, rawDamageCacheSnapshot{
					key:  key,
					data: val.data,
					fp:   fp,
				})
			}
		}
		cache.mu.Unlock()

		globalCachedMatchDamageIndex.resolveScopeBatch(scope, snaps, consumeRecord)
	}

	a.historyGamesMu.Lock()
	mainHistory := a.historyGames
	a.historyGamesMu.Unlock()
	scanHistoryCache(mainHistory)

	if a.sgp != nil {
		a.sgp.mu.Lock()
		sgpHistory := a.sgp.historyGames
		a.sgp.mu.Unlock()
		if sgpHistory != nil && sgpHistory != mainHistory {
			scanHistoryCache(sgpHistory)
		}
	}

	if a.riot != nil {
		// 同步读取 riotProvider 内存对局缓存，覆盖刚下载尚未落盘或仅驻内存的 Riot 对局（已是结构体，零 JSON 解析）。
		a.riot.cacheMu.Lock()
		memMatches := make([]*riotMatch, 0, len(a.riot.matchCache))
		for _, m := range a.riot.matchCache {
			if m != nil {
				memMatches = append(memMatches, m)
			}
		}
		a.riot.cacheMu.Unlock()
		for _, m := range memMatches {
			info := &m.Info
			dur := riotMatchDurationSeconds(info)
			if dur > 0 && dur < remakeFallbackMaxDurationSeconds {
				continue
			}
			earlyAny := false
			for _, part := range info.Participants {
				if part.GameEndedInEarlySurrender {
					earlyAny = true
					break
				}
			}
			if earlyAny {
				continue
			}
			for _, part := range info.Participants {
				cands := byChamp[part.ChampionID]
				if len(cands) == 0 {
					continue
				}
				pRef := strings.ToLower(strings.TrimSpace(part.PUUID))
				var acc *targetAccumulator
				for _, c := range cands {
					if c.key.playerRefLower == pRef {
						acc = c
						break
					}
				}
				if acc == nil {
					continue
				}
				phys := historyIntValue(part.PhysicalDamageDealtToChampions)
				magic := historyIntValue(part.MagicDamageDealtToChampions)
				trueDmg := historyIntValue(part.TrueDamageDealtToChampions)
				if phys == nil || magic == nil || trueDmg == nil {
					continue
				}
				pVal, mVal, tVal := *phys, *magic, *trueDmg
				if pVal < 0 || mVal < 0 || tVal < 0 || pVal+mVal+tVal <= 0 {
					continue
				}
				addTopSample(acc, cachedDamageSample{
					gameID:    info.GameID,
					createdAt: info.GameCreation,
					phys:      pVal,
					magic:     mVal,
					trueDmg:   tVal,
				})
			}
		}
	}

	if a.riot != nil && a.riot.matchDisk != nil {
		disk := a.riot.matchDisk
		scope := cachedMatchDamageScopeKey("disk", disk)

		disk.mu.Lock()
		snaps := make([]rawDamageCacheSnapshot, 0, len(disk.entries))
		for k, env := range disk.entries {
			if len(env.Data) > 0 {
				key := env.Key
				if key == "" {
					key = k
				}
				fp := cachedMatchDamageFingerprint{
					dataLen:   len(env.Data),
					hash:      env.Hash,
					fetchedAt: env.FetchedAt,
				}
				if fp.hash == "" {
					fp.sampleHash = fastMatchJSONSampleFingerprint(env.Data)
				}
				snaps = append(snaps, rawDamageCacheSnapshot{
					key:  key,
					data: env.Data,
					fp:   fp,
				})
			}
		}
		disk.mu.Unlock()

		globalCachedMatchDamageIndex.resolveScopeBatch(scope, snaps, consumeRecord)
	}

	result := make(map[cachedDamageLookupKey]playerChampionRealDamage, len(accumulators))
	for key, acc := range accumulators {
		if len(acc.samples) < tacticsMinRealDamageGames {
			continue
		}
		samples := acc.samples
		var sumP, sumM, sumT float64
		for _, s := range samples {
			sumP += float64(s.phys)
			sumM += float64(s.magic)
			sumT += float64(s.trueDmg)
		}
		n := float64(len(samples))
		result[key] = playerChampionRealDamage{
			PhysicalAvg: sumP / n,
			MagicAvg:    sumM / n,
			TrueAvg:     sumT / n,
			Games:       len(samples),
		}
	}
	return result
}

// lookupCachedPlayerChampionDamage 纯本机扫描已下载战绩缓存（historyGames 与 riot.matchDisk 内存条目），
// 提取该玩家该英雄最近有效对局（过滤重开与 <5 分钟极短局）的真实物理/法术/真实伤害；
// 需至少 5 场且三类伤害字段完整存在，绝不发起任何网络请求。
func (a *app) lookupCachedPlayerChampionDamage(playerRef string, championID int64) (playerChampionRealDamage, bool) {
	playerRef = strings.TrimSpace(playerRef)
	if a == nil || playerRef == "" || championID <= 0 {
		return playerChampionRealDamage{}, false
	}
	res := a.batchLookupCachedPlayersChampionDamage([]cachedDamageLookupTarget{{
		PlayerRef:  playerRef,
		ChampionID: championID,
	}})
	val, ok := res[cachedDamageLookupKey{
		playerRefLower: strings.ToLower(playerRef),
		championID:     championID,
	}]
	return val, ok
}

// summarizeTeamSide 汇总单侧阵容的三维伤害比例（按位置降权辅助、跳过未收录英雄）与机制标签。
func summarizeTeamSide(rawIDs []int64) draftTeamSideSummary {
	return summarizeTeamSideWithMembers(buildTeamDamageMembers(rawIDs, 0, "", nil), nil)
}

func summarizeTeamSideWithMembers(members []teamDamageMember, realLookup func(string, int64) (playerChampionRealDamage, bool)) draftTeamSideSummary {
	summary := draftTeamSideSummary{
		Tags: []string{},
	}
	if len(members) == 0 {
		return summary
	}

	type resolvedMemberDamage struct {
		hasReal bool
		real    playerChampionRealDamage
		hasProf bool
		prof    championCombatProfile
		weight  float64
	}
	resolved := make([]resolvedMemberDamage, len(members))
	var realCarrySum float64
	var realCarryWeight float64

	for i, member := range members {
		if member.ChampionID <= 0 {
			continue
		}
		summary.ChampionCount++
		weight := 1.0
		if normalizeCanonicalLane(member.Position) == "support" {
			weight = tacticsSupportDamageWeight
		}
		prof, profOK := championCombatProfileFor(member.ChampionID)
		if profOK {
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

		var realDmg playerChampionRealDamage
		var realOK bool
		if realLookup != nil && member.PlayerRef != "" {
			realDmg, realOK = realLookup(member.PlayerRef, member.ChampionID)
		}
		if realOK && realDmg.totalAvg() > 0 {
			resolved[i] = resolvedMemberDamage{hasReal: true, real: realDmg, hasProf: profOK, prof: prof, weight: weight}
			realCarrySum += realDmg.totalAvg()
			realCarryWeight += weight
		} else if profOK {
			resolved[i] = resolvedMemberDamage{hasProf: true, prof: prof, weight: weight}
		}
		// 未收录于固定表且无足够真实战绩的英雄直接跳过，不按 50/50 稀释比例。
	}

	// 计算回退固定表成员的基准伤害尺度：若队内存在真实战绩成员，则对齐其等效主力场均伤害，避免单位错配。
	baselineDamage := 100.0
	if realCarryWeight > 0 && realCarrySum > 0 {
		baselineDamage = realCarrySum / realCarryWeight
	}

	var sumPhys, sumMagic, sumTrue float64
	for _, r := range resolved {
		if r.hasReal {
			sumPhys += r.real.PhysicalAvg
			sumMagic += r.real.MagicAvg
			sumTrue += r.real.TrueAvg
		} else if r.hasProf {
			scale := r.weight * baselineDamage / 100.0
			sumPhys += float64(r.prof.PhysicalPct) * scale
			sumMagic += float64(r.prof.MagicPct) * scale
			sumTrue += float64(r.prof.TruePct) * scale
		}
	}
	if sumPhys+sumMagic+sumTrue > 0 {
		summary.Damage = normalizeDamageSplit(sumPhys, sumMagic, sumTrue)
	}

	n := summary.ChampionCount
	if summary.Damage.Physical >= 72 {
		summary.Tags = append(summary.Tags, fmt.Sprintf("偏重物伤 %d%%", summary.Damage.Physical))
	} else if summary.Damage.Magic >= 72 {
		summary.Tags = append(summary.Tags, fmt.Sprintf("偏重法伤 %d%%", summary.Damage.Magic))
	} else if n >= 2 && sumPhys+sumMagic+sumTrue > 0 {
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
	winRate   float64
	pickRate  float64
	playShare float64
	games     int
	rank      int
}

// buildDraftCoachResponse 并行汇聚排位池、高分对位克制、职业对位实证、队友协同、阵容缺口与本机熟练度并综合打分。
func (a *app) buildDraftCoachResponse(ctx context.Context, position string, enemyChampionID int64, allyIDs, enemyIDs, bannedIDs []int64, tier string) draftCoachResponse {
	effectiveEnemyIDs := append([]int64(nil), enemyIDs...)
	if enemyChampionID > 0 {
		effectiveEnemyIDs = dedupePositiveIDs(append(effectiveEnemyIDs, enemyChampionID))
	}
	teamAnalysis := a.analyzeTeamCompForApp(0, enemyChampionID, position, allyIDs, effectiveEnemyIDs)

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
		totalLanePlay := 0
		for _, row := range ranking.Rows {
			if row.ChampionID > 0 && row.Play > 0 {
				totalLanePlay += row.Play
			}
		}
		for _, row := range ranking.Rows {
			if row.ChampionID <= 0 {
				continue
			}
			var share float64
			if totalLanePlay > 0 && row.Play > 0 {
				share = float64(row.Play) / float64(totalLanePlay)
			}
			rankedPool[int64(row.ChampionID)] = draftRankedMeta{
				winRate:   row.WinRate,
				pickRate:  row.PickRate,
				playShare: share,
				games:     row.Play,
				rank:      row.Rank,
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

	// 合并 master_plus 与 emerald_plus 克制统计：优先 master_plus，单英雄样本 <25 时回退 emerald_plus；
	// 若常规克制拉取均失败/超时，零网络复用进程缓存中已有的 MCP 对位指南 counters 列表作兜底。
	fallbackTierName := "emerald_plus"
	if tier != "" && tier != "master_plus" {
		fallbackTierName = tier
	}
	if enemyChampionID > 0 && len(masterRows) == 0 && len(emeraldRows) == 0 {
		if cachedMCP := lookupCachedOPGGMCPCounters(provider, enemyChampionID, position); len(cachedMCP) > 0 {
			emeraldRows = cachedMCP
		}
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

	// 统计本分路候选最大对位样本量，供本分路主流登场率系数评估样本相对充分度。
	maxCounterGames := 0
	for candID := range candidates {
		if g := counterByCand[candID].games; g > maxCounterGames {
			maxCounterGames = g
		}
	}

	// 纯本机读取已连接客户端的熟练度缓存（不外发）。
	localMasteries, top10Rank := a.snapshotLocalMasteries()

	scored := make([]draftCoachRecommendation, 0, len(candidates))
	for candID := range candidates {
		lanePrior := 0.0
		if laneIdx >= 0 {
			if dist, ok := championLanePriors[candID]; ok {
				lanePrior = dist[laneIdx]
			}
		}
		rec := scoreDraftCandidate(
			provider,
			candID,
			lanePrior,
			maxCounterGames,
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
	lanePrior float64,
	maxCounterGames int,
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

	// 本分路主流登场率系数（R339 P4-2b）：
	// 对本分路极低登场率的非常规摇摆/黑科技（先验分路占比 <8% 或排位池登场占比显著偏低且对位样本偏小）
	// 施加温和收缩惩罚，避免冷门黑科技仅靠少量对位样本霸榜；高熟练度绝活或大样本碾压胜率豁免。
	isHighMastery := mastery.ChampionID > 0 && ((masteryRank > 0 && masteryRank <= 5) || mastery.ChampionLevel >= 10)
	overwhelmingCheese := counter.games >= 400 && rawCounterDelta >= 3.0
	if !isHighMastery && !overwhelmingCheese {
		mainstreamCoeff := 1.0
		offMetaPenalty := 0.0
		// 1. 英雄自身在当前分路的先验占比极低（非常规摇摆/客串）。
		if lanePrior > 0 && lanePrior < 0.08 {
			mainstreamCoeff = math.Min(mainstreamCoeff, 0.62)
			offMetaPenalty = math.Max(offMetaPenalty, 3.5)
		} else if lanePrior > 0 && lanePrior < 0.25 && counter.games < 300 {
			mainstreamCoeff = math.Min(mainstreamCoeff, 0.78)
			offMetaPenalty = math.Max(offMetaPenalty, 2.0)
		}
		// 2. 排位池内本分路登场率/样本占比显著偏低（如低登场率法核下路对位样本远少于主流射手）。
		lowLanePick := (meta.pickRate > 0 && meta.pickRate < 2.0) || (meta.playShare > 0 && meta.playShare < 0.015)
		smallRelativeSample := counter.games > 0 && counter.games < 250 && (maxCounterGames == 0 || float64(counter.games) < float64(maxCounterGames)*0.30)
		if lowLanePick && (counter.games == 0 || smallRelativeSample) {
			mainstreamCoeff = math.Min(mainstreamCoeff, 0.72)
			offMetaPenalty = math.Max(offMetaPenalty, 2.5)
		} else if smallRelativeSample && lanePrior > 0 && lanePrior < 0.60 {
			mainstreamCoeff = math.Min(mainstreamCoeff, 0.80)
			offMetaPenalty = math.Max(offMetaPenalty, 1.8)
		}
		if mainstreamCoeff < 1.0 && breakdown.Counter > 0 {
			breakdown.Counter *= mainstreamCoeff
		}
		if offMetaPenalty > 0 {
			breakdown.Meta -= offMetaPenalty
		}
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
// loadOPGGRankedDetailRaw 拉取指定英雄、分路与段位的完整 OP.GG 排位详情原始结构，
// 供选人推荐克制统计与战术页按段位对位胜率/常规构建回退复用。
func loadOPGGRankedDetailRaw(ctx context.Context, provider *championProvider, championID int, position, tier string) (opggStructuredDetail, error) {
	if provider == nil || championID <= 0 {
		return opggStructuredDetail{}, errors.New("invalid champion provider")
	}
	spec, requestPath, query, err := opggDetailRequest("ranked", championID, position, tier)
	if err != nil {
		return opggStructuredDetail{}, err
	}
	query, dataVersion, err := provider.applyOPGGRequestVersion(ctx, spec, query)
	if err != nil {
		return opggStructuredDetail{}, err
	}
	requestPosition := spec.requestPosition(position)
	cacheKey := opggDetailCacheKey("ranked", spec.Region, championID, requestPosition, tier, dataVersion)
	data, _, err := provider.fetchWithMetadataCacheKey(ctx, opggChampionHost, requestPath, query, championJSONMax, "application/json", cacheKey)
	if err != nil {
		return opggStructuredDetail{}, err
	}
	var payload opggStructuredDetail
	if json.Unmarshal(data, &payload) != nil || (payload.Data.Summary.ID != 0 && payload.Data.Summary.ID != championID) {
		return opggStructuredDetail{}, errors.New("OP.GG champion counters response changed")
	}
	return payload, nil
}

// extractOPGGCounterRows 从 OP.GG 排位详情中提取指定分路的对位统计行。
func extractOPGGCounterRows(payload opggStructuredDetail, position string) []opggCounter {
	if len(payload.Data.Counters) > 0 {
		return payload.Data.Counters
	}
	for _, posRow := range payload.Data.Summary.Positions {
		if normalizeCanonicalLane(posRow.Name) == normalizeCanonicalLane(position) && len(posRow.Counters) > 0 {
			return posRow.Counters
		}
	}
	return nil
}

// extractOPGGMatchupStats 从对位统计行中匹配指定敌方英雄的胜率与场次。
func extractOPGGMatchupStats(rows []opggCounter, enemyChampionID int64) (float64, int, bool) {
	for _, row := range rows {
		if int64(row.ChampionID) == enemyChampionID && row.Play > 0 {
			return round1(float64(row.Win) * 100.0 / float64(row.Play)), row.Play, true
		}
	}
	return 0, 0, false
}

// 避免冷启动未拉取 catalog 时因 championMeta 为空而丢弃全部克制行。
func loadOPGGCounterRowsRaw(ctx context.Context, provider *championProvider, championID int, position, tier string) ([]opggCounter, error) {
	payload, err := loadOPGGRankedDetailRaw(ctx, provider, championID, position, tier)
	if err != nil {
		return nil, err
	}
	return extractOPGGCounterRows(payload, position), nil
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

// tacticsSummonerSpell 表示对位专属推荐的召唤师技能双槽组合及其统计数据。
type tacticsSummonerSpell struct {
	SpellIds []int64 `json:"spellIds"`
	WinRate  float64 `json:"winRate,omitempty"`
	PickRate float64 `json:"pickRate,omitempty"`
	Games    int     `json:"games,omitempty"`
}

// tacticsAllyPartner 描述本局最核心我方搭档（中野/上野/下辅）的 2v2 协同胜率与配合标签。
type tacticsAllyPartner struct {
	ChampionID   int64    `json:"championId"`
	ChampionName string   `json:"championName"`
	Position     string   `json:"position,omitempty"`
	WinRate      float64  `json:"winRate,omitempty"`
	Games        int      `json:"games,omitempty"`
	ComboTags    []string `json:"comboTags,omitempty"`
}

// tacticsEnemyThreat 描述敌方打野或强游走/开团核心威胁的节奏与防抓应对标签。
type tacticsEnemyThreat struct {
	ChampionID   int64    `json:"championId"`
	ChampionName string   `json:"championName"`
	Position     string   `json:"position,omitempty"`
	ThreatTags   []string `json:"threatTags,omitempty"`
	ResponseTips []string `json:"responseTips,omitempty"`
}

// tacticsSynergyAndThreat 聚合「联动协同与防抓重点」双栏数据。
type tacticsSynergyAndThreat struct {
	AllyPartner *tacticsAllyPartner `json:"allyPartner,omitempty"`
	EnemyThreat *tacticsEnemyThreat `json:"enemyThreat,omitempty"`
}

// tacticsMatchupGuide 聚合 1v1 对位态势、时长走势、专属 9 符文、技能加点、召唤师技能与针对出装建议。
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
	SkillOrder        []string                    `json:"skillOrder,omitempty"`
	SkillPriority     []string                    `json:"skillPriority,omitempty"`
	SkillWinRate      float64                     `json:"skillWinRate,omitempty"`
	SkillPickRate     float64                     `json:"skillPickRate,omitempty"`
	SkillGames        int                         `json:"skillGames,omitempty"`
	SummonerSpells    []tacticsSummonerSpell      `json:"summonerSpells,omitempty"`
	PlayStyleLabel    string                      `json:"playStyleLabel,omitempty"`
	CombatTips        []string                    `json:"combatTips,omitempty"`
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
	ChampionID         int64                       `json:"championId,omitempty"`
	EnemyChampionID    int64                       `json:"enemyChampionId,omitempty"`
	Position           string                      `json:"position,omitempty"`
	Tier               string                      `json:"tier"`
	TeamAnalysis       *draftTeamAnalysis          `json:"teamAnalysis,omitempty"`
	Matchup            *tacticsMatchupGuide        `json:"matchup,omitempty"`
	SituationalItems   []tacticsItemRecommendation `json:"situationalItems,omitempty"`
	EnemyAbilities     []gameplayChampionAbility   `json:"enemyAbilities,omitempty"`
	EnemySkillPriority string                      `json:"enemySkillPriority,omitempty"`
	SynergyAndThreat   *tacticsSynergyAndThreat    `json:"synergyAndThreat,omitempty"`
	PatchChanges       []tacticsPatchChange        `json:"patchChanges,omitempty"`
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

	// 1. 双方 5v5 阵容横评（只要敌或我 >=1 人即返回；优先使用本机战绩缓存真实伤害，其次固定表辅助降权）
	var teamAnalysis draftTeamAnalysis
	if len(effectiveAllyIDs) > 0 || len(effectiveEnemyIDs) > 0 {
		teamAnalysis = a.analyzeTeamCompForApp(championID, enemyChampionID, position, effectiveAllyIDs, effectiveEnemyIDs)
		copied := teamAnalysis
		if championCannotBuyBoots(championID) && len(copied.CounterTips) > 0 {
			// R343 P11-1：蛇女（69）无法购买鞋子，移除阵容横评中的鞋类建议短签。
			filtered := make([]string, 0, len(copied.CounterTips))
			for _, tip := range copied.CounterTips {
				if tip == "宜护甲鞋" || tip == "宜水银靴" {
					continue
				}
				filtered = append(filtered, tip)
			}
			copied.CounterTips = filtered
		}
		resp.TeamAnalysis = &copied
	}

	// 4. 内置最新版本（26.24）我方与对位敌方改动摘要（纯内存检索，无改动返回 nil）
	resp.PatchChanges = a.lookupLatestPatchChanges(championID, enemyChampionID)

	// 零网络读取进程内存缓存中的敌方该分路常用主副升（取不到留空，不额外阻塞）。
	provider := a.championDataProvider()
	if enemyChampionID > 0 {
		resp.EnemySkillPriority = lookupCachedEnemySkillPriority(provider, enemyChampionID, position)
	}

	var (
		wg               sync.WaitGroup
		matchup          *tacticsMatchupGuide
		abilities        []gameplayChampionAbility
		synergyAndThreat *tacticsSynergyAndThreat
		resultMu         sync.Mutex
	)

	// 2. 1v1 对位深度指南（OP.GG MCP 优先，失败回退常规对位胜率）
	if championID > 0 && enemyChampionID > 0 && position != "" {
		wg.Add(1)
		go func() {
			defer a.recoverPanic("draft_coach.loadTacticsMatchup")
			defer wg.Done()
			guide := a.loadTacticsMatchup(ctx, championID, enemyChampionID, position, tier, teamAnalysis.Enemy)
			resultMu.Lock()
			matchup = guide
			resultMu.Unlock()
		}()
	}

	// 3. 对位敌方英雄 Q/W/E/R 技能冷却窗口（兼容未连接客户端时自动走 Data Dragon 兜底，并按真实 maxrank 截断）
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

	// 5. 联动协同与防抓重点（复用 30m MCP synergies 缓存与 173 英雄机制表，最多 1 次协同查询、0 Riot 额度）
	if len(effectiveAllyIDs) > 0 || len(effectiveEnemyIDs) > 0 {
		wg.Add(1)
		go func() {
			defer a.recoverPanic("draft_coach.buildSynergyAndThreat")
			defer wg.Done()
			st := a.buildTacticsSynergyAndThreat(ctx, championID, enemyChampionID, position, effectiveAllyIDs, effectiveEnemyIDs)
			if st != nil {
				resultMu.Lock()
				synergyAndThreat = st
				resultMu.Unlock()
			}
		}()
	}

	wg.Wait()
	resp.Matchup = matchup
	resp.EnemyAbilities = abilities
	resp.SynergyAndThreat = synergyAndThreat
	// R345 P11-4：针对装备只从该英雄该位置真实出装（core、fourth、fifth、sixth）里筛选，真实出装没有就不显示。
	if matchup != nil {
		if len(matchup.SituationalItems) > 0 {
			resp.SituationalItems = matchup.SituationalItems
		}
	} else if championID > 0 && teamAnalysis.Enemy.ChampionCount > 0 {
		cachedRegular := collectRegularOPGGDetails(provider, championID, position, tier, nil)
		realItemIDs := collectChampionRealBuildItemIDs(provider, championID, position, nil, cachedRegular)
		if situational := buildSituationalItemsFromRealBuild(championID, position, teamAnalysis.Enemy, realItemIDs); len(situational) > 0 {
			resp.SituationalItems = situational
		}
	}
	return resp
}

// championCannotBuyBoots 判断指定英雄是否受被动限制不能购买任何鞋子（魔蛇之拥 卡西奥佩娅 69）。
func championCannotBuyBoots(championID int64) bool {
	return championID == championIDCassiopeia
}

// loadTacticsMatchup 拉取 OP.GG MCP 对位指南并融合按段位对位胜率、常规构建回退与真实出装针对鞋/散件；失败时降级到常规对位统计。
func (a *app) loadTacticsMatchup(ctx context.Context, championID, enemyChampionID int64, position, tier string, enemySide draftTeamSideSummary) *tacticsMatchupGuide {
	provider := a.championDataProvider()
	mcpClient := a.opggMCPClientFor()

	result := &tacticsMatchupGuide{
		Source:            "opgg-mcp",
		ChampionID:        championID,
		EnemyChampionID:   enemyChampionID,
		Position:          position,
		LaneAdvantage:     "",
		SoloKillAdvantage: "",
	}

	// R343 P11-4：OP.GG MCP lol_get_lane_matchup_guide 不支持 tier 参数，因此并行拉取按段位区分的常规 OP.GG 排位详情：
	// 1) 优先用按 tier 区分的真实对位胜率与场次替换 MCP 固定段位数据；
	// 2) 同时为 P8 提供该英雄该位置的常规加点与出装/召唤师技能回退数据。
	var (
		wg            sync.WaitGroup
		guide         *opggMCPLaneMatchupGuide
		guideErr      error
		tierDetail    opggStructuredDetail
		hasTierDetail bool
	)
	wg.Add(2)
	go func() {
		defer a.recoverPanic("draft_coach.loadTacticsMatchup.mcp")
		defer wg.Done()
		guide, guideErr = mcpClient.fetchLaneMatchupGuide(ctx, championID, enemyChampionID, position)
	}()
	go func() {
		defer a.recoverPanic("draft_coach.loadTacticsMatchup.tierDetail")
		defer wg.Done()
		detailCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		defer cancel()
		if loaded, err := loadOPGGRankedDetailRaw(detailCtx, provider, int(championID), position, tier); err == nil {
			tierDetail = loaded
			hasTierDetail = true
			return
		}
		if cached, ok := lookupCachedRegularOPGGDetailForTier(provider, championID, position, tier); ok {
			tierDetail = cached
			hasTierDetail = true
		}
	}()
	wg.Wait()

	var tierDetailPtr *opggStructuredDetail
	if hasTierDetail {
		tierDetailPtr = &tierDetail
	}
	regularDetails := collectRegularOPGGDetails(provider, championID, position, tier, tierDetailPtr)

	// 优先采用按 tier 区分的对位胜率与场次。
	if hasTierDetail {
		if wr, games, ok := extractOPGGMatchupStats(extractOPGGCounterRows(tierDetail, position), enemyChampionID); ok {
			result.WinRate = wr
			result.Games = games
		}
	}

	if guideErr == nil && guide != nil {
		// 按 tier 取不到对位胜率与场次时，再回退 MCP 胜率与场次。
		if result.Games == 0 {
			for _, c := range guide.Counters {
				if c.ChampionID == enemyChampionID && c.Play > 0 {
					result.WinRate = round1(float64(c.Win) * 100.0 / float64(c.Play))
					result.Games = c.Play
					break
				}
			}
		}
		// R345 P11-2：对位样本不足 30 场时不用于下优劣/均势结论，LaneAdvantage 与 SoloKillAdvantage 保持未知（""）。
		if result.Games >= tacticsMinMatchupGames {
			result.LaneAdvantage = resolveAdvantageSide(guide.LaneAdvantageChampion, provider, championID, enemyChampionID)
			result.SoloKillAdvantage = resolveAdvantageSide(guide.LaneSoloKillAdvantageChampion, provider, championID, enemyChampionID)
		}
		result.GameLengths = buildTacticsGameLengths(guide.GameLengths)

		// R343 P8 + R345 P11-3：出装、召唤师技能与加点统一过小样本门禁；护甲鞋/水银靴仅在真实出装达标时才能提到第 1。
		regularBoots := extractRegularOPGGItemGroups(regularDetails, "boots")
		result.StarterItems = buildTacticsItemsWithFallback(guide.StarterItems, extractRegularOPGGItemGroups(regularDetails, "starter"), 2)
		if championCannotBuyBoots(championID) {
			result.Boots = nil
		} else {
			baseBoots := buildTacticsItemsWithFallback(guide.Boots, regularBoots, 2)
			result.Boots = overlayEnemyBootRulesFromPools(baseBoots, [][]opggMCPItemGroup{guide.Boots, regularBoots}, enemySide)
		}
		result.CoreItems = buildTacticsItemsWithFallback(guide.CoreItems, extractRegularOPGGItemGroups(regularDetails, "core"), 3)
		result.SummonerSpells = buildTacticsSummonerSpellsWithFallback(guide.SummonerSpells, extractRegularOPGGItemGroups(regularDetails, "spells"), 2)

		// R345 P11-4：针对装备只从该英雄该位置真实出装数据（core、fourth、fifth、sixth）里筛选。
		realItemIDs := collectChampionRealBuildItemIDs(provider, championID, position, guide, regularDetails)
		result.SituationalItems = buildSituationalItemsFromRealBuild(championID, position, enemySide, realItemIDs)

		result.RunePage = buildTacticsRunePage(provider, championID, position, guide.Runes, guide.SummonerSpells)
		if result.RunePage != nil && len(result.SummonerSpells) > 0 && len(result.SummonerSpells[0].SpellIds) == 2 {
			result.RunePage.Spell1ID = result.SummonerSpells[0].SpellIds[0]
			result.RunePage.Spell2ID = result.SummonerSpells[0].SpellIds[1]
		}

		// 提取对位最优 15 级技能加点（>= 30 场门禁 + 常规回退 + 主副升与显示顺序严格一致）。
		skillOrder, skillPriority, skillWR, skillPR, skillGames := buildTacticsSkillPlanWithDetails(regularDetails, guide.Skills, guide.SkillMasteries)
		result.SkillOrder = skillOrder
		result.SkillPriority = skillPriority
		result.SkillWinRate = skillWR
		result.SkillPickRate = skillPR
		result.SkillGames = skillGames
		result.PlayStyleLabel = mapTacticsPlayStyleLabel(guide.RecommendedPlayStyle)
		result.CombatTips = buildTacticsCombatTips(result.LaneAdvantage, result.SoloKillAdvantage, result.WinRate, result.Games, enemyChampionID, result.GameLengths)
		return result
	}

	// MCP 超时或不可用时静默降级至常规 OP.GG 对位数据，确保至少返回真实胜率、场次与真实针对出装。
	result.Source = "opgg-fallback"
	if skillOrder, skillPriority, skillWR, skillPR, skillGames := buildTacticsSkillPlanWithDetails(regularDetails, nil, nil); len(skillOrder) > 0 || len(skillPriority) > 0 {
		result.SkillOrder = skillOrder
		result.SkillPriority = skillPriority
		result.SkillWinRate = skillWR
		result.SkillPickRate = skillPR
		result.SkillGames = skillGames
	}
	regularBoots := extractRegularOPGGItemGroups(regularDetails, "boots")
	result.StarterItems = buildTacticsItemsWithFallback(nil, extractRegularOPGGItemGroups(regularDetails, "starter"), 2)
	result.CoreItems = buildTacticsItemsWithFallback(nil, extractRegularOPGGItemGroups(regularDetails, "core"), 3)
	result.SummonerSpells = buildTacticsSummonerSpellsWithFallback(nil, extractRegularOPGGItemGroups(regularDetails, "spells"), 2)
	realItemIDs := collectChampionRealBuildItemIDs(provider, championID, position, nil, regularDetails)
	result.SituationalItems = buildSituationalItemsFromRealBuild(championID, position, enemySide, realItemIDs)
	result.CombatTips = buildTacticsCombatTips(result.LaneAdvantage, result.SoloKillAdvantage, result.WinRate, result.Games, enemyChampionID, nil)
	if championCannotBuyBoots(championID) {
		result.Boots = nil
	} else {
		baseBoots := buildTacticsItemsWithFallback(nil, regularBoots, 2)
		result.Boots = overlayEnemyBootRulesFromPools(baseBoots, [][]opggMCPItemGroup{regularBoots}, enemySide)
	}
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

// resolveAdvantageSide 将 OP.GG 返回的优势英雄英文名映射为 "self" / "enemy" / "even"；
// 空串或无法识别的英雄名统一返回 ""（未知），绝不默认填 "even"。
func resolveAdvantageSide(label string, provider *championProvider, championID, enemyChampionID int64) string {
	norm := normalizeAdvantageToken(label)
	if norm == "" {
		return ""
	}
	if norm == "even" {
		return "even"
	}
	if matchesChampionToken(norm, provider, championID) {
		return "self"
	}
	if matchesChampionToken(norm, provider, enemyChampionID) {
		return "enemy"
	}
	return ""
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

// buildTacticsRunePage 按贝叶斯收缩胜率选出对位最优完整 9 符文方案，并与进程缓存中的常规 OP.GG 符文对比标出 diffPerkIds。
// 先筛出满足样本门槛（Play >= 30 且 PickRate >= 0.05）的候选页，无达标项时放宽至全部合法 9 符文页；
// 候选页按贝叶斯收缩胜率 (win + 40*0.50) / (play + 40) 降序择优（同分再比 Play），避免低胜率默认页盖过真反制页。
func buildTacticsRunePage(provider *championProvider, championID int64, position string, runes []opggMCPRune, spells []opggMCPItemGroup) *tacticsRunePage {
	type validRune struct {
		idx          int
		rune         opggMCPRune
		pickRateFrac float64
		shrunkWR     float64
	}
	valid := make([]validRune, 0, len(runes))
	totalPlay := 0
	for i, r := range runes {
		if r.PrimaryPageID <= 0 || r.SecondaryPageID <= 0 || r.PrimaryPageID == r.SecondaryPageID {
			continue
		}
		if len(r.PrimaryRuneIDs) != 4 || len(r.SecondaryRuneIDs) != 2 || len(r.StatModIDs) != 3 {
			continue
		}
		if r.Play > 0 {
			totalPlay += r.Play
		}
		valid = append(valid, validRune{idx: i, rune: r})
	}
	if len(valid) == 0 {
		return nil
	}
	eligible := make([]validRune, 0, len(valid))
	for i := range valid {
		r := valid[i].rune
		pr := r.PickRate
		if pr > 1.0 {
			pr /= 100.0
		}
		if pr <= 0 && totalPlay > 0 && r.Play > 0 {
			pr = float64(r.Play) / float64(totalPlay)
		}
		valid[i].pickRateFrac = pr
		valid[i].shrunkWR = (float64(r.Win) + 40.0*0.50) / (float64(r.Play) + 40.0)
		if r.Play >= 30 && pr >= 0.05 {
			eligible = append(eligible, valid[i])
		}
	}
	pool := eligible
	if len(pool) == 0 {
		pool = valid
	}
	sort.SliceStable(pool, func(i, j int) bool {
		if math.Abs(pool[i].shrunkWR-pool[j].shrunkWR) > 1e-9 {
			return pool[i].shrunkWR > pool[j].shrunkWR
		}
		if pool[i].rune.Play != pool[j].rune.Play {
			return pool[i].rune.Play > pool[j].rune.Play
		}
		return pool[i].idx < pool[j].idx
	})
	chosen := pool[0].rune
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
	for _, payload := range lookupCachedRegularOPGGDetails(provider, championID, position) {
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

// buildTacticsItems 将 OP.GG 装备统计切片过小样本门禁后整理为前 limit 条标准出装项。
// 优先采用 >= 30 场样本，不足则采用 >= 10 场样本；若全部为个位数场次，则仅保留场次最多 1 条并清零胜率/选用率/场次。
func buildTacticsItems(raw []opggMCPItemGroup, limit int) []tacticsItemRecommendation {
	return buildTacticsItemsWithFallback(raw, nil, limit)
}

// buildTacticsItemsWithFallback 对位出装经小样本门禁筛选；当对位全为个位数场次（< 10 场）时，
// 优先回退到常规构建（>= 10 场），常规也无达标项时仅选场次最多 1 条并隐藏胜率、选用率与个位数场次。
func buildTacticsItemsWithFallback(raw, regularFallback []opggMCPItemGroup, limit int) []tacticsItemRecommendation {
	if limit <= 0 {
		return nil
	}
	if reliable := selectReliableTacticsItems(raw, limit); len(reliable) > 0 {
		return reliable
	}
	if reliable := selectReliableTacticsItems(regularFallback, limit); len(reliable) > 0 {
		return reliable
	}
	// 无任何 >= 10 场样本时，优先从对位候选（其次常规候选）中挑场次最多 1 条，并隐藏胜率、选用率与场次。
	if best, ok := selectMostPlayedTacticsItemHidden(raw); ok {
		return []tacticsItemRecommendation{best}
	}
	if best, ok := selectMostPlayedTacticsItemHidden(regularFallback); ok {
		return []tacticsItemRecommendation{best}
	}
	return nil
}

// selectReliableTacticsItems 按充足样本（>=30 优先，否则 >=10）筛选并排序出装组合，杜绝个位数场次噪声。
func selectReliableTacticsItems(raw []opggMCPItemGroup, limit int) []tacticsItemRecommendation {
	if len(raw) == 0 || limit <= 0 {
		return nil
	}
	type itemCand struct {
		ids      []int64
		play     int
		win      int
		pickRate float64
		idx      int
		score    float64
	}
	cleaned := make([]itemCand, 0, len(raw))
	seen := make(map[string]int, len(raw))
	totalPlay := 0
	for idx, item := range raw {
		ids := dedupePositiveIDs(item.IDs)
		if len(ids) == 0 {
			continue
		}
		if item.Play > 0 {
			totalPlay += item.Play
		}
		var kb strings.Builder
		for i, id := range ids {
			if i > 0 {
				kb.WriteByte(',')
			}
			kb.WriteString(strconv.FormatInt(id, 10))
		}
		key := kb.String()
		if prevIdx, exists := seen[key]; exists {
			if item.Play > cleaned[prevIdx].play {
				cleaned[prevIdx].play = item.Play
				cleaned[prevIdx].win = item.Win
				cleaned[prevIdx].pickRate = item.PickRate
			}
			continue
		}
		seen[key] = len(cleaned)
		cleaned = append(cleaned, itemCand{
			ids:      ids,
			play:     item.Play,
			win:      item.Win,
			pickRate: item.PickRate,
			idx:      idx,
		})
	}
	if len(cleaned) == 0 {
		return nil
	}

	preferred := make([]itemCand, 0, len(cleaned))
	normal := make([]itemCand, 0, len(cleaned))
	for i := range cleaned {
		c := cleaned[i]
		pr := c.pickRate
		if pr > 1.0 {
			pr /= 100.0
		}
		if pr <= 0 && totalPlay > 0 && c.play > 0 {
			pr = float64(c.play) / float64(totalPlay)
		}
		shrunk := (float64(c.win) + 30.0*0.50) / (float64(c.play) + 30.0)
		c.score = pr*0.65 + shrunk*0.35
		if c.play >= tacticsPreferredBuildGames {
			preferred = append(preferred, c)
		}
		if c.play >= tacticsMinBuildGames {
			normal = append(normal, c)
		}
	}
	pool := preferred
	if len(pool) == 0 {
		pool = normal
	}
	if len(pool) == 0 {
		return nil
	}
	sort.SliceStable(pool, func(i, j int) bool {
		if math.Abs(pool[i].score-pool[j].score) > 1e-9 {
			return pool[i].score > pool[j].score
		}
		if pool[i].play != pool[j].play {
			return pool[i].play > pool[j].play
		}
		return pool[i].idx < pool[j].idx
	})
	if len(pool) > limit {
		pool = pool[:limit]
	}
	out := make([]tacticsItemRecommendation, 0, len(pool))
	for _, c := range pool {
		var wr, pr float64
		if c.play > 0 {
			wr = round1(float64(c.win) * 100.0 / float64(c.play))
		}
		if c.pickRate > 0 {
			pr = c.pickRate
			if pr <= 1.0 {
				pr *= 100.0
			}
			pr = round1(pr)
		}
		out = append(out, tacticsItemRecommendation{
			ItemIDs:  c.ids,
			WinRate:  wr,
			PickRate: pr,
			Games:    c.play,
		})
	}
	return out
}

// selectMostPlayedTacticsItemHidden 从极小样本出装列表中选场次最多 1 条并清零统计，防止个位数场次带虚假胜率展示。
func selectMostPlayedTacticsItemHidden(raw []opggMCPItemGroup) (tacticsItemRecommendation, bool) {
	bestPlay := -1
	var bestIDs []int64
	for _, item := range raw {
		ids := dedupePositiveIDs(item.IDs)
		if len(ids) == 0 {
			continue
		}
		if item.Play > bestPlay {
			bestPlay = item.Play
			bestIDs = ids
		}
	}
	if len(bestIDs) == 0 {
		return tacticsItemRecommendation{}, false
	}
	return tacticsItemRecommendation{
		ItemIDs:  bestIDs,
		WinRate:  0,
		PickRate: 0,
		Games:    0,
	}, true
}

// defensiveBootQualified 判断单双鞋子推荐条目是否达到真实出装样本（>=30 场）与选用率（>=5%）门槛。
func defensiveBootQualified(item tacticsItemRecommendation) bool {
	return item.Games >= tacticsMinDefensiveBootGames && item.PickRate >= tacticsMinDefensiveBootPickRate
}

// findQualifiedDefensiveBootInPools 从该英雄该位置完整的真实鞋子出装池中查找满足样本与选用率门槛的指定鞋子。
func findQualifiedDefensiveBootInPools(rawPools [][]opggMCPItemGroup, itemID int64) (tacticsItemRecommendation, bool) {
	for _, pool := range rawPools {
		if len(pool) == 0 {
			continue
		}
		totalPlay := 0
		for _, row := range pool {
			if row.Play > 0 {
				totalPlay += row.Play
			}
		}
		var best *tacticsItemRecommendation
		for _, row := range pool {
			ids := dedupePositiveIDs(row.IDs)
			if len(ids) != 1 || ids[0] != itemID || row.Play < tacticsMinDefensiveBootGames {
				continue
			}
			prPct := row.PickRate
			if prPct > 0 && prPct <= 1.0 {
				prPct *= 100.0
			}
			if prPct <= 0 && totalPlay > 0 {
				prPct = float64(row.Play) * 100.0 / float64(totalPlay)
			}
			if prPct < tacticsMinDefensiveBootPickRate {
				continue
			}
			cand := tacticsItemRecommendation{
				ItemIDs:  []int64{itemID},
				WinRate:  round1(float64(row.Win) * 100.0 / float64(row.Play)),
				PickRate: round1(prPct),
				Games:    row.Play,
			}
			if best == nil || cand.Games > best.Games {
				copied := cand
				best = &copied
			}
		}
		if best != nil {
			return *best, true
		}
	}
	return tacticsItemRecommendation{}, false
}

// overlayEnemyBootRules 结合敌方 5 人伤害/硬控特征，仅在敌方 >=3 人且该鞋已在真实鞋子列表中达到最低样本与选用率时提到第 1；
// 真实出装不存在或不达标时绝不硬插到第 1。
func overlayEnemyBootRules(boots []tacticsItemRecommendation, enemy draftTeamSideSummary) []tacticsItemRecommendation {
	return overlayEnemyBootRulesFromPools(boots, nil, enemy)
}

func overlayEnemyBootRulesFromPools(boots []tacticsItemRecommendation, rawPools [][]opggMCPItemGroup, enemy draftTeamSideSummary) []tacticsItemRecommendation {
	result := append([]tacticsItemRecommendation(nil), boots...)
	if enemy.ChampionCount < tacticsMinEnemiesForBootRule {
		return result
	}
	maxLen := max(2, len(result))
	promoteIfQualified := func(itemID int64, tag, reason string) {
		for i := range result {
			if len(result[i].ItemIDs) == 1 && result[i].ItemIDs[0] == itemID {
				if !defensiveBootQualified(result[i]) {
					return
				}
				result[i].Tag = tag
				result[i].Reason = reason
				if i > 0 {
					promoted := result[i]
					result = append([]tacticsItemRecommendation{promoted}, append(result[:i], result[i+1:]...)...)
				}
				return
			}
		}
		if found, ok := findQualifiedDefensiveBootInPools(rawPools, itemID); ok {
			found.Tag = tag
			found.Reason = reason
			result = append([]tacticsItemRecommendation{found}, result...)
			if len(result) > maxLen {
				result = result[:maxLen]
			}
		}
	}
	if enemy.Damage.Magic >= 65 && enemy.hardCCCount >= 2 {
		promoteIfQualified(itemMercurysTreads, "防法伤/控", "敌方多法伤且硬控多")
	}
	if enemy.Damage.Physical >= 78 {
		promoteIfQualified(itemPlatedSteelcaps, "对抗重物伤", "敌方物理伤害偏高")
	}
	return result
}

// collectChampionRealBuildItemIDs 汇总该英雄该位置真实出装数据（core、fourth、fifth、sixth）里的全部装备 ID（零额外网络请求）。
func collectChampionRealBuildItemIDs(provider *championProvider, championID int64, position string, guide *opggMCPLaneMatchupGuide, regularDetails []opggStructuredDetail) map[int64]bool {
	items := make(map[int64]bool, 32)
	addIDs := func(ids []int64) {
		for _, id := range ids {
			if id > 0 {
				items[id] = true
			}
		}
	}
	addMetricGroups := func(groups []opggMCPItemGroup) {
		hasReliable := false
		for _, g := range groups {
			if g.Play >= tacticsMinBuildGames {
				hasReliable = true
				break
			}
		}
		for _, g := range groups {
			if hasReliable && g.Play < tacticsMinBuildGames {
				continue
			}
			addIDs(g.IDs)
		}
	}
	if guide != nil {
		addMetricGroups(guide.CoreItems)
	}
	for _, detail := range regularDetails {
		var coreGroups []opggMCPItemGroup
		for _, row := range detail.Data.CoreItems {
			ids := make([]int64, 0, len(row.IDs))
			for _, id := range row.IDs {
				if id > 0 {
					ids = append(ids, int64(id))
				}
			}
			if len(ids) > 0 {
				coreGroups = append(coreGroups, opggMCPItemGroup{IDs: ids, Play: row.Play, Win: row.Win, PickRate: row.PickRate})
			}
		}
		addMetricGroups(coreGroups)
	}
	// 读取进程缓存中该英雄该位置的 4/5/6 件出装（OP.GG RSC v3|opgg-depth 缓存与 liveEnrich 缓存）。
	for id := range lookupCachedRealBuildDepthItemIDs(provider, championID, position) {
		items[id] = true
	}
	return items
}

// lookupCachedRealBuildDepthItemIDs 零网络扫描进程缓存，提取指定英雄与分路的第四、五、六件真实出装 ID 集合。
func lookupCachedRealBuildDepthItemIDs(provider *championProvider, championID int64, position string) map[int64]bool {
	if provider == nil || championID <= 0 {
		return nil
	}
	slug := ""
	if key := championKeyForID(provider, championID); key != "" {
		slug = strings.ToLower(championOPGGSlug(key))
	}
	if slug == "" {
		provider.mu.Lock()
		slug = strings.ToLower(strings.TrimSpace(provider.championMeta[int(championID)].Slug))
		provider.mu.Unlock()
	}
	pos := normalizeCanonicalLane(position)
	out := make(map[int64]bool, 24)
	addDepthMap := func(depths map[int][]championMetricRow) {
		for _, d := range []int{4, 5, 6} {
			for _, row := range depths[d] {
				for _, asset := range row.Assets {
					if asset.ID > 0 {
						out[int64(asset.ID)] = true
					}
				}
			}
		}
	}

	if provider.cache != nil && slug != "" {
		prefix := "v3|opgg-depth|" + slug + "|"
		c := provider.cache
		now := c.cacheNow()
		var rawList [][]byte
		c.mu.Lock()
		for k, env := range c.entries {
			if !strings.HasPrefix(k, prefix) || len(env.Data) == 0 || !now.Before(env.StaleUntil) {
				continue
			}
			parts := strings.Split(k, "|")
			if pos != "" && len(parts) >= 4 && normalizeCanonicalLane(parts[3]) != pos {
				continue
			}
			rawList = append(rawList, append([]byte(nil), env.Data...))
		}
		c.mu.Unlock()
		for _, raw := range rawList {
			depths := parseExpandedOPGGDepthRows(expandedOPGGItemDepths(raw))
			addDepthMap(depths)
			// 兼容单测或简化 JSON 结构 {"depth_4_item_rows":[{"ids":[3036]}]}
			var simple map[string][]struct {
				IDs []int64 `json:"ids"`
			}
			if json.Unmarshal(raw, &simple) == nil {
				for _, key := range []string{"depth_4_item_rows", "depth_5_item_rows", "depth_6_item_rows"} {
					for _, row := range simple[key] {
						for _, id := range row.IDs {
							if id > 0 {
								out[id] = true
							}
						}
					}
				}
			}
		}
	}

	// 同时检查 liveEnrich 内存中已就绪的 OP.GG/QQ101 4/5/6 件出装。
	provider.liveEnrichMu.Lock()
	for k, enrich := range provider.liveEnrich {
		if enrich == nil {
			continue
		}
		if slug != "" && !strings.Contains(strings.ToLower(k), slug) && !strings.Contains(k, strconv.FormatInt(championID, 10)) {
			continue
		}
		if pos != "" && !strings.Contains(strings.ToLower(k), pos) {
			continue
		}
		enrich.mu.Lock()
		if len(enrich.depths.rows) > 0 {
			addDepthMap(enrich.depths.rows)
		}
		enrich.mu.Unlock()
	}
	provider.liveEnrichMu.Unlock()

	return out
}

// buildSituationalItemsFromRealBuild 仅从该英雄该位置的真实出装（core、fourth、fifth、sixth）里筛选符合敌方特征用途的针对装备；
// 真实出装里没有就不显示，绝不硬塞不适合该英雄的固定装备模板。
func buildSituationalItemsFromRealBuild(championID int64, position string, enemy draftTeamSideSummary, realItemIDs map[int64]bool) []tacticsItemRecommendation {
	if championID <= 0 || enemy.ChampionCount == 0 || len(realItemIDs) == 0 {
		return nil
	}
	prof, _ := championCombatProfileFor(championID)
	isTank := prof.Tank

	pickFromReal := func(candidates []int64, limit int) []int64 {
		picked := make([]int64, 0, limit)
		seen := make(map[int64]bool, limit)
		for _, id := range candidates {
			if id <= 0 || seen[id] || !realItemIDs[id] {
				continue
			}
			seen[id] = true
			picked = append(picked, id)
			if len(picked) >= limit {
				break
			}
		}
		return picked
	}

	out := make([]tacticsItemRecommendation, 0, 3)

	// 1. 敌方 >=2 强回复 → 从真实出装中挑选重伤装备
	if enemy.HighHealCount >= 2 {
		gwOrder := []int64{
			itemMortalReminder, itemMorellonomicon, itemThornmail, itemChempunkChainsword,
			itemExecutionersCalling, itemOblivionOrb, itemBrambleVest,
		}
		if ids := pickFromReal(gwOrder, 2); len(ids) > 0 {
			out = append(out, tacticsItemRecommendation{
				ItemIDs: ids,
				Tag:     "重伤",
				Reason:  "敌方强回复",
			})
		}
	}

	// 2. 敌方 >=2 重装前排 → 从真实出装中挑选穿透/百分比打肉装备
	if enemy.TankCount >= 2 && !isTank {
		antiTankOrder := []int64{
			itemLordDominiksRegards, itemMortalReminder, itemSeryldasGrudge, itemBlackCleaver, itemBladeOfRuinedKing, itemKrakenSlayer,
			itemLiandrysTorment, itemVoidStaff, itemCryptbloom, itemRiftmaker,
		}
		if ids := pickFromReal(antiTankOrder, 2); len(ids) > 0 {
			out = append(out, tacticsItemRecommendation{
				ItemIDs: ids,
				Tag:     "打前排",
				Reason:  "敌方重装前排",
			})
		}
	}

	// 3. 敌方 >=2 突进高爆发 → 从真实出装中挑选保命装备
	if enemy.DiveCount >= 2 && !isTank {
		var defensiveOrder []int64
		reason := "敌方多突进爆发"
		if enemy.Damage.Magic >= 55 {
			reason = "敌方多法伤突进"
			defensiveOrder = []int64{
				itemMawOfMalmortius, itemHexdrinker, itemBansheesVeil, itemZhonyasHourglass,
				itemEdgeOfNight, itemImmortalShieldbow, itemGuardianAngel, itemSteraksGage, itemDeathsDance, itemMercurialScimitar,
				itemLocketOfIronSolari, itemMikaelsBlessing,
			}
		} else {
			defensiveOrder = []int64{
				itemZhonyasHourglass, itemGuardianAngel, itemImmortalShieldbow, itemEdgeOfNight,
				itemSteraksGage, itemDeathsDance, itemBansheesVeil, itemMawOfMalmortius, itemHexdrinker, itemMercurialScimitar,
				itemLocketOfIronSolari, itemMikaelsBlessing,
			}
		}
		if ids := pickFromReal(defensiveOrder, 2); len(ids) > 0 {
			out = append(out, tacticsItemRecommendation{
				ItemIDs: ids,
				Tag:     "保命",
				Reason:  reason,
			})
		}
	}

	return out
}

// buildSituationalItems 无真实出装数据时不凭空推荐任何针对装备，统一返回 nil。
func buildSituationalItems(championID int64, position string, enemy draftTeamSideSummary) []tacticsItemRecommendation {
	return buildSituationalItemsFromRealBuild(championID, position, enemy, nil)
}

// loadEnemyAbilitiesSafe 安全加载敌方英雄 Q/W/E/R 技能冷却并按真实 maxrank 截断冗余级数：
// 客户端已连接时直接复用 loadChampionAbilitiesWithFallback；未连接时直接走 Data Dragon 兜底避免空客户端 panic。
func (a *app) loadEnemyAbilitiesSafe(ctx context.Context, enemyChampionID int64) []gameplayChampionAbility {
	if a == nil || enemyChampionID <= 0 {
		return nil
	}
	provider := a.championDataProvider()
	if client, _, err := a.gameplayClient(); err == nil && client != nil {
		if abilities, abErr := a.loadChampionAbilitiesWithFallback(ctx, client, enemyChampionID); abErr == nil && len(abilities) > 0 {
			return normalizeEnemyAbilityCooldowns(provider, enemyChampionID, abilities)
		}
	}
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
	return normalizeEnemyAbilityCooldowns(provider, enemyChampionID, result)
}

// nonStandardAbilityMaxRanks 记录英雄联盟中技能最高等级不遵循常规 Q5/W5/E5/R3 规则的特殊英雄。
var nonStandardAbilityMaxRanks = map[int64]map[string]int{
	43:  {"Q": 5, "W": 5, "E": 5, "R": 4}, // 卡尔玛
	60:  {"Q": 5, "W": 5, "E": 5, "R": 4}, // 伊莉丝
	76:  {"Q": 5, "W": 5, "E": 5, "R": 4}, // 奈德丽
	77:  {"Q": 6, "W": 6, "E": 6, "R": 6}, // 乌迪尔
	126: {"Q": 6, "W": 6, "E": 6, "R": 1}, // 杰斯
	523: {"Q": 6, "W": 6, "E": 6, "R": 3}, // 厄斐琉斯
}

// lookupCachedDDragonMaxRanks 零网络读取进程缓存的 Data Dragon 英雄详情 JSON，提取各技能真实 maxrank。
func lookupCachedDDragonMaxRanks(provider *championProvider, championID int64) map[string]int {
	if provider == nil || provider.cache == nil || championID <= 0 {
		return nil
	}
	key := championKeyForID(provider, championID)
	if key == "" {
		return nil
	}
	suffix := "/data/zh_cn/champion/" + strings.ToLower(key) + ".json"
	c := provider.cache
	now := c.cacheNow()
	var raw []byte
	c.mu.Lock()
	for k, entry := range c.entries {
		if len(entry.Data) == 0 || !now.Before(entry.StaleUntil) {
			continue
		}
		if strings.Contains(strings.ToLower(k), suffix) {
			raw = append([]byte(nil), entry.Data...)
			break
		}
	}
	c.mu.Unlock()
	if len(raw) == 0 {
		return nil
	}
	var payload struct {
		Data map[string]struct {
			Spells []struct {
				MaxRank int `json:"maxrank"`
			} `json:"spells"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &payload) != nil || len(payload.Data) == 0 {
		return nil
	}
	slots := []string{"Q", "W", "E", "R"}
	for _, detail := range payload.Data {
		if len(detail.Spells) == 0 {
			continue
		}
		out := make(map[string]int, 4)
		for i, sp := range detail.Spells {
			if i >= len(slots) {
				break
			}
			if sp.MaxRank > 0 {
				out[slots[i]] = sp.MaxRank
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

// normalizeEnemyAbilityCooldowns 按技能真实 maxrank 截断冗余冷却级数（如 LCU 返回的 R 5 级填充 [100,80,60,60,60] → [100,80,60]）。
func normalizeEnemyAbilityCooldowns(provider *championProvider, championID int64, abilities []gameplayChampionAbility) []gameplayChampionAbility {
	if len(abilities) == 0 {
		return abilities
	}
	ddRanks := lookupCachedDDragonMaxRanks(provider, championID)
	specialRanks := nonStandardAbilityMaxRanks[championID]
	out := make([]gameplayChampionAbility, len(abilities))
	for i, ab := range abilities {
		copied := ab
		copied.Costs = cloneNumbers(ab.Costs)
		copied.Cooldowns = cloneNumbers(ab.Cooldowns)
		copied.Ranges = cloneNumbers(ab.Ranges)

		slot := strings.ToUpper(strings.TrimSpace(copied.Slot))
		maxRank := 5
		if slot == "R" {
			maxRank = 3
		}
		if r := specialRanks[slot]; r > 0 {
			maxRank = r
		}
		if r := ddRanks[slot]; r > 0 {
			maxRank = r
		}
		if maxRank > 0 && len(copied.Cooldowns) > maxRank {
			copied.Cooldowns = copied.Cooldowns[:maxRank]
		}
		out[i] = copied
	}
	return out
}

// ============================================================================
// P4-2c/2d：对位技能加点、召唤师技能、中文对线短签、敌方主副升与联动防抓数据
// ============================================================================

// tacticsSkillCandidate 表示归一化后的单条技能加点候选方案。
type tacticsSkillCandidate struct {
	order        []string
	play         int
	win          int
	pickRate     float64
	pickRateFrac float64
	shrunkWR     float64
}

// collectTacticsSkillCandidates 从 MCP 技能加点切片中汇总去重后的有效加点序列。
func collectTacticsSkillCandidates(skills []opggMCPSkillBuild, masteries []opggMCPSkillMastery) []tacticsSkillCandidate {
	var cands []tacticsSkillCandidate
	seen := make(map[string]int, len(skills)+len(masteries)*2)
	addCand := func(rawOrder []string, play, win int, pr float64) {
		cleaned := sanitizeSkillOrder(rawOrder, 15)
		if len(cleaned) < 3 {
			return
		}
		key := strings.Join(cleaned, "")
		if idx, exists := seen[key]; exists {
			if play > cands[idx].play {
				cands[idx].play = play
				cands[idx].win = win
				cands[idx].pickRate = pr
			}
			return
		}
		seen[key] = len(cands)
		cands = append(cands, tacticsSkillCandidate{
			order:    cleaned,
			play:     play,
			win:      win,
			pickRate: pr,
		})
	}
	for _, s := range skills {
		addCand(s.Order, s.Play, s.Win, s.PickRate)
	}
	for _, m := range masteries {
		for _, b := range m.Builds {
			pr := b.PickRate
			if pr <= 0 {
				pr = m.PickRate
			}
			addCand(b.Order, b.Play, b.Win, pr)
		}
	}
	return cands
}

// collectRegularSkillCandidates 从常规 OP.GG 排位详情列表中提取对应英雄/分路的技能加点候选。
func collectRegularSkillCandidates(details []opggStructuredDetail) []tacticsSkillCandidate {
	var cands []tacticsSkillCandidate
	seen := make(map[string]int, 8)
	for _, payload := range details {
		for _, m := range payload.Data.SkillMasteries {
			for _, b := range m.Builds {
				cleaned := sanitizeSkillOrder(b.Order, 15)
				if len(cleaned) < 3 {
					continue
				}
				pr := b.PickRate
				if pr <= 0 {
					pr = m.PickRate
				}
				key := strings.Join(cleaned, "")
				if idx, exists := seen[key]; exists {
					if b.Play > cands[idx].play {
						cands[idx].play = b.Play
						cands[idx].win = b.Win
						cands[idx].pickRate = pr
					}
					continue
				}
				seen[key] = len(cands)
				cands = append(cands, tacticsSkillCandidate{
					order:    cleaned,
					play:     b.Play,
					win:      b.Win,
					pickRate: pr,
				})
			}
		}
	}
	return cands
}

// selectQualifiedSkillCandidate 从候选中筛选满足 play >= tacticsMinSkillGames(30) 的最优加点方案。
// 若存在完整 15 级达标方案则优先在其中择优，并按 pick_rate >= 10% 与贝叶斯收缩胜率排序。
func selectQualifiedSkillCandidate(cands []tacticsSkillCandidate, requireFull15 bool) (tacticsSkillCandidate, bool) {
	if len(cands) == 0 {
		return tacticsSkillCandidate{}, false
	}
	totalPlay := 0
	for _, c := range cands {
		if c.play > 0 {
			totalPlay += c.play
		}
	}
	qualified := make([]tacticsSkillCandidate, 0, len(cands))
	for _, c := range cands {
		if c.play < tacticsMinSkillGames {
			continue
		}
		if requireFull15 && len(c.order) < 15 {
			continue
		}
		prFrac := c.pickRate
		if prFrac > 1.0 {
			prFrac /= 100.0
		}
		if prFrac <= 0 && totalPlay > 0 && c.play > 0 {
			prFrac = float64(c.play) / float64(totalPlay)
		}
		c.pickRateFrac = prFrac
		c.shrunkWR = (float64(c.win) + 40.0*0.50) / (float64(c.play) + 40.0)
		qualified = append(qualified, c)
	}
	if len(qualified) == 0 {
		return tacticsSkillCandidate{}, false
	}
	eligible := make([]tacticsSkillCandidate, 0, len(qualified))
	for _, c := range qualified {
		if c.pickRateFrac >= 0.10 {
			eligible = append(eligible, c)
		}
	}
	pool := eligible
	if len(pool) == 0 {
		pool = qualified
	}
	sort.SliceStable(pool, func(i, j int) bool {
		if math.Abs(pool[i].shrunkWR-pool[j].shrunkWR) > 1e-9 {
			return pool[i].shrunkWR > pool[j].shrunkWR
		}
		return pool[i].play > pool[j].play
	})
	return pool[0], true
}

// selectMostPlayedSkillCandidate 在没有任何达标方案时选出场次最多的候选（同场次优先更完整的加点序列）。
func selectMostPlayedSkillCandidate(cands []tacticsSkillCandidate) (tacticsSkillCandidate, bool) {
	if len(cands) == 0 {
		return tacticsSkillCandidate{}, false
	}
	best := cands[0]
	for _, c := range cands[1:] {
		if c.play > best.play || (c.play == best.play && len(c.order) > len(best.order)) {
			best = c
		}
	}
	return best, true
}

// formatSkillCandidateMetrics 提取达标加点方案的展示胜率、选用率与场次。
func formatSkillCandidateMetrics(chosen tacticsSkillCandidate) (winRate, pickRate float64, games int) {
	if chosen.play > 0 {
		winRate = round1(float64(chosen.win) * 100.0 / float64(chosen.play))
		games = chosen.play
	}
	if chosen.pickRate > 0 {
		prVal := chosen.pickRate
		if prVal <= 1.0 {
			prVal *= 100.0
		}
		pickRate = round1(prVal)
	}
	return winRate, pickRate, games
}

// buildTacticsSkillPlan 从 MCP skills / skill_masteries 按 R343 P8 样本门禁选出最优 15 级加点：
// 1) 对位加点必须 play >= 30 才参与排序；
// 2) 不足 30 场（或非完整 15 级）时，回退该英雄该位置的常规加点（同样需 >= 30 场）；
// 3) 常规加点也无达标方案时，从候选里选场次最多者并隐藏胜率与选用率（winRate=0, pickRate=0, games=0）；
// 4) 主副升（priority）严格由最终显示的加点顺序推导，绝不与加点顺序矛盾。
func buildTacticsSkillPlan(
	provider *championProvider,
	championID int64,
	position string,
	skills []opggMCPSkillBuild,
	masteries []opggMCPSkillMastery,
) (order []string, priority []string, winRate float64, pickRate float64, games int) {
	regularDetails := lookupCachedRegularOPGGDetails(provider, championID, position)
	return buildTacticsSkillPlanWithDetails(regularDetails, skills, masteries)
}

// buildTacticsSkillPlanWithDetails 结合预载的常规 OP.GG 详情列表执行 P8 技能加点选择与一致化主副升推导。
func buildTacticsSkillPlanWithDetails(
	regularDetails []opggStructuredDetail,
	skills []opggMCPSkillBuild,
	masteries []opggMCPSkillMastery,
) (order []string, priority []string, winRate float64, pickRate float64, games int) {
	mcpCands := collectTacticsSkillCandidates(skills, masteries)
	regCands := collectRegularSkillCandidates(regularDetails)

	// 1. 优先采用 >= 30 场的完整 15 级对位加点。
	if chosen, ok := selectQualifiedSkillCandidate(mcpCands, true); ok {
		order = chosen.order
		priority = deriveSkillPriorityFromOrder(order)
		winRate, pickRate, games = formatSkillCandidateMetrics(chosen)
		return order, priority, winRate, pickRate, games
	}

	// 2. 对位不足 30 场或无完整 15 级时，回退至该英雄该位置的常规加点（同样需 >= 30 场）。
	if regChosen, ok := selectQualifiedSkillCandidate(regCands, true); ok {
		order = regChosen.order
		priority = deriveSkillPriorityFromOrder(order)
		winRate, pickRate, games = formatSkillCandidateMetrics(regChosen)
		return order, priority, winRate, pickRate, games
	}
	if regChosen, ok := selectQualifiedSkillCandidate(regCands, false); ok {
		order = regChosen.order
		priority = deriveSkillPriorityFromOrder(order)
		winRate, pickRate, games = formatSkillCandidateMetrics(regChosen)
		return order, priority, winRate, pickRate, games
	}

	// 3. 若对位有 >= 30 场的非完整加点且无常规 15 级加点，保留该达标对位加点。
	if chosen, ok := selectQualifiedSkillCandidate(mcpCands, false); ok {
		order = chosen.order
		priority = deriveSkillPriorityFromOrder(order)
		winRate, pickRate, games = formatSkillCandidateMetrics(chosen)
		return order, priority, winRate, pickRate, games
	}

	// 4. 对位与常规均无 >= 30 场方案时：选场次最多的方案，并隐藏胜率、选用率与小样本场次。
	if fallback, ok := selectMostPlayedSkillCandidate(mcpCands); ok {
		order = fallback.order
		priority = deriveSkillPriorityFromOrder(order)
		return order, priority, 0, 0, 0
	}
	if fallback, ok := selectMostPlayedSkillCandidate(regCands); ok {
		order = fallback.order
		priority = deriveSkillPriorityFromOrder(order)
		return order, priority, 0, 0, 0
	}

	// 5. 兜底：无任何加点序列时才退回上游主副升标签。
	for _, m := range masteries {
		if p := sanitizeSkillPriority(m.IDs); len(p) >= 2 {
			return nil, p, 0, 0, 0
		}
	}
	for _, payload := range regularDetails {
		for _, m := range payload.Data.SkillMasteries {
			if p := sanitizeSkillPriority(m.IDs); len(p) >= 2 {
				return nil, p, 0, 0, 0
			}
		}
	}
	return nil, nil, 0, 0, 0
}

func sanitizeSkillOrder(raw []string, limit int) []string {
	if len(raw) == 0 || limit <= 0 {
		return nil
	}
	out := make([]string, 0, min(len(raw), limit))
	for _, s := range raw {
		slot := strings.ToUpper(strings.TrimSpace(s))
		if slot == "Q" || slot == "W" || slot == "E" || slot == "R" {
			out = append(out, slot)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

func sanitizeSkillPriority(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, 3)
	seen := make(map[string]bool, 3)
	for _, s := range raw {
		slot := strings.ToUpper(strings.TrimSpace(s))
		if (slot == "Q" || slot == "W" || slot == "E") && !seen[slot] {
			seen[slot] = true
			out = append(out, slot)
		}
	}
	return out
}

// deriveSkillPriorityFromOrder 根据 1~15 级加点顺序推导主副升（最先点满 5 级者居前，未满 5 级按点数与达成时机决胜）。
func deriveSkillPriorityFromOrder(order []string) []string {
	if len(order) == 0 {
		return nil
	}
	counts := map[string]int{"Q": 0, "W": 0, "E": 0}
	maxedAt := map[string]int{"Q": 999, "W": 999, "E": 999}
	lastUpAt := map[string]int{"Q": 999, "W": 999, "E": 999}
	for idx, slot := range order {
		if slot != "Q" && slot != "W" && slot != "E" {
			continue
		}
		counts[slot]++
		lastUpAt[slot] = idx + 1
		if counts[slot] == 5 && maxedAt[slot] == 999 {
			maxedAt[slot] = idx + 1
		}
	}
	skills := []string{"Q", "W", "E"}
	sort.SliceStable(skills, func(i, j int) bool {
		a, b := skills[i], skills[j]
		if maxedAt[a] != maxedAt[b] {
			return maxedAt[a] < maxedAt[b]
		}
		if counts[a] != counts[b] {
			return counts[a] > counts[b]
		}
		return lastUpAt[a] < lastUpAt[b]
	})
	out := make([]string, 0, 3)
	for _, s := range skills {
		if counts[s] > 0 {
			out = append(out, s)
		}
	}
	return out
}

// lookupCachedRegularOPGGSkillBuild 零网络读取进程内存中指定英雄/分路的常规 OP.GG 技能加点与主副升。
func lookupCachedRegularOPGGSkillBuild(provider *championProvider, championID int64, position string) ([]string, []string) {
	payloads := lookupCachedRegularOPGGDetails(provider, championID, position)
	for _, payload := range payloads {
		for _, m := range payload.Data.SkillMasteries {
			prio := sanitizeSkillPriority(m.IDs)
			for _, b := range m.Builds {
				if ord := sanitizeSkillOrder(b.Order, 15); len(ord) >= 3 {
					if len(prio) < 2 {
						prio = deriveSkillPriorityFromOrder(ord)
					}
					return ord, prio
				}
			}
			if len(prio) >= 2 {
				return nil, prio
			}
		}
	}
	return nil, nil
}

// lookupCachedEnemySkillPriority 零网络从进程缓存提取敌方英雄在该分路的常用主副升，格式化为 "主 Q 副 E"，取不到留空。
func lookupCachedEnemySkillPriority(provider *championProvider, enemyChampionID int64, position string) string {
	if provider == nil || enemyChampionID <= 0 {
		return ""
	}
	if _, prio := lookupCachedRegularOPGGSkillBuild(provider, enemyChampionID, position); len(prio) >= 2 {
		return fmt.Sprintf("主 %s 副 %s", prio[0], prio[1])
	}
	// 再检查进程内存中是否已缓存以敌方英雄为视角的 MCP 对位指南。
	if provider.cache == nil {
		return ""
	}
	prefix := fmt.Sprintf("v1|%s|mcp-lane-matchup|%d|", opggPageHost, enemyChampionID)
	pos := normalizeCanonicalLane(position)
	c := provider.cache
	now := c.cacheNow()
	var matched []byte
	c.mu.Lock()
	for k, entry := range c.entries {
		if !strings.HasPrefix(k, prefix) || len(entry.Data) == 0 || !now.Before(entry.StaleUntil) {
			continue
		}
		if pos != "" && !strings.HasSuffix(k, "|"+pos) {
			continue
		}
		matched = append([]byte(nil), entry.Data...)
		break
	}
	c.mu.Unlock()
	if len(matched) == 0 {
		return ""
	}
	var guide opggMCPLaneMatchupGuide
	if json.Unmarshal(matched, &guide) != nil {
		return ""
	}
	_, prio, _, _, _ := buildTacticsSkillPlan(nil, enemyChampionID, position, guide.Skills, guide.SkillMasteries)
	if len(prio) >= 2 {
		return fmt.Sprintf("主 %s 副 %s", prio[0], prio[1])
	}
	return ""
}

// lookupCachedRegularOPGGDetails 零网络扫描进程内缓存的 OP.GG 常规英雄详情，按分路精确匹配与新鲜度排序返回。
func lookupCachedRegularOPGGDetails(provider *championProvider, championID int64, position string) []opggStructuredDetail {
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
	out := make([]opggStructuredDetail, 0, len(list))
	for _, cand := range list {
		var payload opggStructuredDetail
		if json.Unmarshal(cand.data, &payload) == nil {
			out = append(out, payload)
		}
	}
	return out
}

// lookupCachedRegularOPGGDetailForTier 精确按英雄、分路与段位零网络查找进程缓存的 OP.GG 排位详情（绝不跨段位借用）。
func lookupCachedRegularOPGGDetailForTier(provider *championProvider, championID int64, position, tier string) (opggStructuredDetail, bool) {
	if provider == nil || provider.cache == nil || championID <= 0 {
		return opggStructuredDetail{}, false
	}
	champIDStr := strconv.FormatInt(championID, 10)
	upperPos := strings.ToUpper(normalizeCanonicalLane(position))
	normTier := strings.ToLower(strings.TrimSpace(tier))
	if normTier == "" {
		normTier = championCounterFallbackTier
	}
	c := provider.cache
	now := c.cacheNow()

	var (
		bestData []byte
		bestAt   time.Time
	)
	c.mu.Lock()
	for key, entry := range c.entries {
		if len(entry.Data) == 0 || !now.Before(entry.StaleUntil) {
			continue
		}
		if !strings.HasPrefix(key, "v3|opgg-detail|ranked|") {
			continue
		}
		parts := strings.Split(key, "|")
		if len(parts) < 8 || parts[4] != champIDStr {
			continue
		}
		if upperPos != "" && !strings.EqualFold(parts[5], upperPos) {
			continue
		}
		if !strings.EqualFold(parts[6], normTier) {
			continue
		}
		if bestData == nil || entry.FetchedAt.After(bestAt) {
			bestAt = entry.FetchedAt
			bestData = append([]byte(nil), entry.Data...)
		}
	}
	c.mu.Unlock()
	if len(bestData) == 0 {
		return opggStructuredDetail{}, false
	}
	var payload opggStructuredDetail
	if json.Unmarshal(bestData, &payload) != nil {
		return opggStructuredDetail{}, false
	}
	return payload, true
}

// collectRegularOPGGDetails 合并当次按段位加载的排位详情与进程缓存详情，供 P8 常规加点与出装回退按优先级检索。
func collectRegularOPGGDetails(provider *championProvider, championID int64, position, tier string, fetched *opggStructuredDetail) []opggStructuredDetail {
	cached := lookupCachedRegularOPGGDetails(provider, championID, position)
	out := make([]opggStructuredDetail, 0, len(cached)+2)
	if fetched != nil {
		out = append(out, *fetched)
	} else if tierCached, ok := lookupCachedRegularOPGGDetailForTier(provider, championID, position, tier); ok {
		out = append(out, tierCached)
	}
	out = append(out, cached...)
	return out
}

// extractRegularOPGGItemGroups 从常规 OP.GG 排位详情列表中提取指定分类的出装/召唤师技能统计。
func extractRegularOPGGItemGroups(details []opggStructuredDetail, kind string) []opggMCPItemGroup {
	var out []opggMCPItemGroup
	for _, payload := range details {
		var rows []opggMetric
		switch kind {
		case "starter":
			rows = payload.Data.StarterItems
		case "boots":
			rows = payload.Data.Boots
		case "core":
			rows = payload.Data.CoreItems
		case "spells":
			rows = payload.Data.SummonerSpells
		}
		for _, row := range rows {
			if len(row.IDs) == 0 {
				continue
			}
			ids := make([]int64, 0, len(row.IDs))
			for _, id := range row.IDs {
				if id > 0 {
					ids = append(ids, int64(id))
				}
			}
			if len(ids) == 0 {
				continue
			}
			out = append(out, opggMCPItemGroup{
				IDs:      ids,
				Play:     row.Play,
				Win:      row.Win,
				PickRate: row.PickRate,
			})
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

// buildTacticsSummonerSpells 提取前 limit 组过样本门禁的高选用/高胜率召唤师技能双槽组合。
func buildTacticsSummonerSpells(raw []opggMCPItemGroup, limit int) []tacticsSummonerSpell {
	return buildTacticsSummonerSpellsWithFallback(raw, nil, limit)
}

// buildTacticsSummonerSpellsWithFallback 对位召唤师技能经小样本门禁（>= 30 优先，否则 >= 10）筛选；
// 全部为个位数场次时优先回退常规构建，常规也无达标项时仅选场次最多 1 组并隐藏胜率、选用率与场次。
func buildTacticsSummonerSpellsWithFallback(raw, regularFallback []opggMCPItemGroup, limit int) []tacticsSummonerSpell {
	if limit <= 0 {
		return nil
	}
	if reliable := selectReliableTacticsSummonerSpells(raw, limit); len(reliable) > 0 {
		return reliable
	}
	if reliable := selectReliableTacticsSummonerSpells(regularFallback, limit); len(reliable) > 0 {
		return reliable
	}
	if best, ok := selectMostPlayedTacticsSummonerSpellHidden(raw); ok {
		return []tacticsSummonerSpell{best}
	}
	if best, ok := selectMostPlayedTacticsSummonerSpellHidden(regularFallback); ok {
		return []tacticsSummonerSpell{best}
	}
	return nil
}

// selectReliableTacticsSummonerSpells 筛选满足样本门禁（>=30 优先，否则 >=10）的召唤师技能双槽组合。
func selectReliableTacticsSummonerSpells(raw []opggMCPItemGroup, limit int) []tacticsSummonerSpell {
	if len(raw) == 0 || limit <= 0 {
		return nil
	}
	type spellCand struct {
		ids      []int64
		play     int
		win      int
		pickRate float64
		score    float64
	}
	deduped := make([]spellCand, 0, len(raw))
	seen := make(map[string]int, len(raw))
	totalPlay := 0
	for _, item := range raw {
		if len(item.IDs) != 2 || item.IDs[0] <= 0 || item.IDs[1] <= 0 || item.IDs[0] == item.IDs[1] {
			continue
		}
		if item.Play > 0 {
			totalPlay += item.Play
		}
		a, b := item.IDs[0], item.IDs[1]
		if a > b {
			a, b = b, a
		}
		pairKey := fmt.Sprintf("%d|%d", a, b)
		if prevIdx, exists := seen[pairKey]; exists {
			if item.Play > deduped[prevIdx].play {
				deduped[prevIdx].ids = []int64{item.IDs[0], item.IDs[1]}
				deduped[prevIdx].play = item.Play
				deduped[prevIdx].win = item.Win
				deduped[prevIdx].pickRate = item.PickRate
			}
			continue
		}
		seen[pairKey] = len(deduped)
		deduped = append(deduped, spellCand{
			ids:      []int64{item.IDs[0], item.IDs[1]},
			play:     item.Play,
			win:      item.Win,
			pickRate: item.PickRate,
		})
	}
	if len(deduped) == 0 {
		return nil
	}

	preferred := make([]spellCand, 0, len(deduped))
	normal := make([]spellCand, 0, len(deduped))
	for _, c := range deduped {
		shrunk := (float64(c.win) + 30.0*0.50) / (float64(c.play) + 30.0)
		pr := c.pickRate
		if pr > 1.0 {
			pr /= 100.0
		}
		if pr <= 0 && totalPlay > 0 && c.play > 0 {
			pr = float64(c.play) / float64(totalPlay)
		}
		// 兼顾主流选用率与胜率，保证最常见与高胜率备选排在前两位。
		c.score = pr*0.65 + shrunk*0.35
		if c.play >= tacticsPreferredBuildGames {
			preferred = append(preferred, c)
		}
		if c.play >= tacticsMinBuildGames {
			normal = append(normal, c)
		}
	}
	cands := preferred
	if len(cands) == 0 {
		cands = normal
	}
	if len(cands) == 0 {
		return nil
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if math.Abs(cands[i].score-cands[j].score) > 1e-9 {
			return cands[i].score > cands[j].score
		}
		return cands[i].play > cands[j].play
	})
	if len(cands) > limit {
		cands = cands[:limit]
	}
	out := make([]tacticsSummonerSpell, 0, len(cands))
	for _, c := range cands {
		var wr, pr float64
		if c.play > 0 {
			wr = round1(float64(c.win) * 100.0 / float64(c.play))
		}
		if c.pickRate > 0 {
			pr = c.pickRate
			if pr <= 1.0 {
				pr *= 100.0
			}
			pr = round1(pr)
		}
		out = append(out, tacticsSummonerSpell{
			SpellIds: c.ids,
			WinRate:  wr,
			PickRate: pr,
			Games:    c.play,
		})
	}
	return out
}

// selectMostPlayedTacticsSummonerSpellHidden 从极小样本召唤师技能列表中选场次最多 1 组并清零统计。
func selectMostPlayedTacticsSummonerSpellHidden(raw []opggMCPItemGroup) (tacticsSummonerSpell, bool) {
	bestPlay := -1
	var bestIDs []int64
	for _, item := range raw {
		if len(item.IDs) != 2 || item.IDs[0] <= 0 || item.IDs[1] <= 0 || item.IDs[0] == item.IDs[1] {
			continue
		}
		if item.Play > bestPlay {
			bestPlay = item.Play
			bestIDs = []int64{item.IDs[0], item.IDs[1]}
		}
	}
	if len(bestIDs) != 2 {
		return tacticsSummonerSpell{}, false
	}
	return tacticsSummonerSpell{
		SpellIds: bestIDs,
		WinRate:  0,
		PickRate: 0,
		Games:    0,
	}, true
}

// mapTacticsPlayStyleLabel 将 OP.GG 推荐打法枚举映射为纯中文标签，其他值一律留空。
func mapTacticsPlayStyleLabel(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "aggressive":
		return "宜主动换血"
	case "defensive":
		return "宜稳健发育"
	case "roam", "roaming":
		return "宜推线游走"
	default:
		return ""
	}
}

// buildTacticsCombatTips 基于线权/单杀归属、样本充足度、敌方英雄机制标签与发力期曲线确定性合成纯中文对线博弈短签。
// R345 P11-1/P11-2：当胜率 <= 0 或对位样本不足 30 场时，绝不输出「对位势均力敌」「占优」「偏弱势」等对线结论；
// 严禁透传任何上游英文文本或添加统计口径说明。
func buildTacticsCombatTips(laneAdv, soloAdv string, winRate float64, games int, enemyChampionID int64, gameLengths []tacticsGameLengthPoint) []string {
	tips := make([]string, 0, 3)
	addTip := func(tip string) {
		if tip == "" || len(tips) >= 3 {
			return
		}
		for _, existing := range tips {
			if existing == tip {
				return
			}
		}
		tips = append(tips, tip)
	}

	hasReliableMatchup := winRate > 0 && games >= tacticsMinMatchupGames

	// 1. 线权与单杀态势（仅样本充足 >= 30 场且胜率有效时才输出结论）
	if hasReliableMatchup {
		switch {
		case laneAdv == "self" && soloAdv == "self":
			addTip("前期线权占优，主动换血压刀")
		case laneAdv == "self" && soloAdv == "enemy":
			addTip("推线换血占优，警惕敌方单杀")
		case laneAdv == "self":
			addTip("前期具备线权，推线抢先支援")
		case laneAdv == "enemy" && soloAdv == "enemy":
			addTip("对线弱势偏难，稳健补刀防单杀")
		case laneAdv == "enemy":
			addTip("前期让线控兵，稳健发育防越塔")
		case soloAdv == "self":
			addTip("抓敌方技能空档，积极寻找单杀")
		case soloAdv == "enemy":
			addTip("敌方爆发单杀高，留好保命技能")
		}
	}

	// 2. 敌方英雄核心机制应对
	if enemyChampionID > 0 {
		prof, ok := championCombatProfileFor(enemyChampionID)
		if ok {
			switch {
			case prof.HighHeal:
				addTip("敌方回复较强，避开长换血早出重伤")
			case prof.Engage && prof.HardCC:
				addTip("留位移技能防敌方先手硬控留人")
			case prof.Dive:
				addTip("敌方突进爆发强，留反手控制拉扯")
			case prof.Poke:
				addTip("走位躲远程消耗，抓技能空档反打")
			case prof.HardCC:
				addTip("注意规避敌方关键控制后再换血")
			case prof.Tank:
				addTip("前期难击杀前排，控线发育等团战")
			}
		}
	}

	// 3. 发力期前后走势（样本充足时采纳）
	if hasReliableMatchup && len(gameLengths) >= 2 {
		earlyWR := gameLengths[0].WinRate
		lateWR := gameLengths[len(gameLengths)-1].WinRate
		if lateWR-earlyWR >= 2.5 {
			addTip("中后期发力更强，稳住对线发育期")
		} else if earlyWR-lateWR >= 2.5 {
			addTip("前期强势窗口明显，尽早滚雪球扩大优势")
		}
	}
	if hasReliableMatchup && len(tips) < 2 {
		if winRate >= 52.0 {
			addTip("对位胜率占优，控好兵线扩大领先")
		} else if winRate <= 48.0 {
			addTip("对位偏弱势，多配合打野联动破局")
		} else {
			addTip("对位势均力敌，控好兵线抓失误换血")
		}
	}
	if len(tips) < 2 {
		addTip("留意敌方关键技能冷却窗口换血")
	}
	return tips
}

// buildTacticsSynergyAndThreat 构造「联动协同与防抓重点」双栏数据：
// - AllyPartner：按中野/上野/下辅优先选定核心搭档，最多触发 1 次已带 30m 缓存的 MCP synergies 查询；
// - EnemyThreat：优先识别敌方打野，次选强游走/强开团威胁最高者，生成纯中文威胁与防抓标签。
// 任一侧暂未识别则留空，两侧均未识别返回 nil 以自动隐藏整卡。
func (a *app) buildTacticsSynergyAndThreat(
	ctx context.Context,
	championID, enemyChampionID int64,
	position string,
	effectiveAllyIDs, effectiveEnemyIDs []int64,
) *tacticsSynergyAndThreat {
	provider := a.championDataProvider()
	mcpClient := a.opggMCPClientFor()
	myPos := normalizeCanonicalLane(position)
	if myPos == "" && championID > 0 {
		myPos = championPrimaryLane(championID)
	}

	allyPartner := buildTacticsAllyPartner(ctx, provider, mcpClient, championID, myPos, effectiveAllyIDs)
	enemyThreat := buildTacticsEnemyThreat(provider, enemyChampionID, myPos, effectiveEnemyIDs)
	if allyPartner == nil && enemyThreat == nil {
		return nil
	}
	return &tacticsSynergyAndThreat{
		AllyPartner: allyPartner,
		EnemyThreat: enemyThreat,
	}
}

func buildTacticsAllyPartner(
	ctx context.Context,
	provider *championProvider,
	mcpClient *opggMCPClient,
	championID int64,
	myPos string,
	effectiveAllyIDs []int64,
) *tacticsAllyPartner {
	if championID <= 0 || myPos == "" {
		return nil
	}
	otherAllies := make([]int64, 0, len(effectiveAllyIDs))
	for _, id := range dedupePositiveIDs(effectiveAllyIDs) {
		if id > 0 && id != championID {
			otherAllies = append(otherAllies, id)
		}
	}
	if len(otherAllies) == 0 {
		return nil
	}

	// 利用五分路联合推断为已见我方队友确定分路，确保上/中单优先配打野、下辅互配、打野配中/上/辅。
	allyLanes := inferTeamMemberLanes(effectiveAllyIDs, championID, myPos)
	partnerOrder := map[string][]string{
		"top":     {"jungle", "mid", "support", "adc"},
		"mid":     {"jungle", "support", "top", "adc"},
		"adc":     {"support", "jungle", "mid", "top"},
		"support": {"adc", "jungle", "mid", "top"},
		"jungle":  {"mid", "top", "support", "adc"},
	}[myPos]
	laneRank := make(map[string]int, len(partnerOrder))
	for i, lane := range partnerOrder {
		laneRank[lane] = i + 1
	}

	type partnerCand struct {
		id       int64
		lane     string
		priority int
	}
	cands := make([]partnerCand, 0, len(otherAllies))
	for _, id := range otherAllies {
		lane := allyLanes[id]
		if lane == "" || lane == myPos {
			lane = championPrimaryLane(id)
		}
		if lane == "" || lane == myPos {
			continue
		}
		prio := laneRank[lane]
		if prio == 0 {
			prio = 99
		}
		cands = append(cands, partnerCand{id: id, lane: lane, priority: prio})
	}
	if len(cands) == 0 {
		return nil
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].priority != cands[j].priority {
			return cands[i].priority < cands[j].priority
		}
		return cands[i].id < cands[j].id
	})

	chosen := cands[0]
	var winRate float64
	var games int

	// 最多执行 1 次已带 30m 内存缓存的 MCP synergies 查询；若我方是打野且多个队友候选均有缓存则选协同分最高者。
	if mcpClient != nil {
		synCtx, cancel := context.WithTimeout(ctx, 2000*time.Millisecond)
		defer cancel()
		rows, err := mcpClient.fetchChampionSynergies(synCtx, championID, myPos, chosen.lane)
		if err == nil && len(rows) > 0 {
			for _, row := range rows {
				if row.SynergyChampionID == chosen.id && row.Play > 0 {
					winRate = round1(resolveOPGGWinRatePct(row.Win, row.Play, row.WinRate))
					games = row.Play
					break
				}
			}
		}
	}

	return &tacticsAllyPartner{
		ChampionID:   chosen.id,
		ChampionName: championDisplayName(provider, chosen.id),
		Position:     chosen.lane,
		WinRate:      winRate,
		Games:        games,
		ComboTags:    buildAllyComboTags(championID, chosen.id, myPos, chosen.lane),
	}
}

func inferTeamMemberLanes(teamIDs []int64, anchorID int64, anchorLane string) map[int64]string {
	ids := dedupePositiveIDs(teamIDs)
	result := make(map[int64]string, len(ids))
	if len(ids) == 0 {
		return result
	}
	if len(ids) <= 5 {
		slots := make([]laneInferenceSlot, 0, len(ids))
		for idx, id := range ids {
			explicit := -1
			if id == anchorID && anchorLane != "" {
				explicit = canonicalLaneIndex(anchorLane)
			}
			slots = append(slots, laneInferenceSlot{
				index:        idx,
				championID:   id,
				locked:       true,
				explicitLane: explicit,
			})
		}
		assigned := solveEnemyLaneAssignments("InProgress", slots, nil)
		for idx, lane := range assigned {
			if idx >= 0 && idx < len(ids) && lane != "" {
				result[ids[idx]] = lane
			}
		}
		if anchorID > 0 && anchorLane != "" {
			result[anchorID] = anchorLane
		}
	}
	for _, id := range ids {
		if result[id] == "" {
			result[id] = championPrimaryLane(id)
		}
	}
	return result
}

func buildAllyComboTags(selfID, partnerID int64, selfPos, partnerPos string) []string {
	selfProf, _ := championCombatProfileFor(selfID)
	partnerProf, _ := championCombatProfileFor(partnerID)
	tags := make([]string, 0, 3)
	add := func(t string) {
		if t == "" || len(tags) >= 3 {
			return
		}
		for _, ex := range tags {
			if ex == t {
				return
			}
		}
		tags = append(tags, t)
	}

	switch {
	case (partnerProf.Engage || partnerProf.HardCC) && !selfProf.Tank:
		add("先手留人")
		if selfProf.HardCC {
			add("控制链衔接")
		} else {
			add("爆发跟伤害")
		}
	case (selfProf.Engage || selfProf.HardCC) && (partnerProf.Dive || !partnerProf.Tank):
		add("主动先手开团")
		add("联动跟伤害")
	case partnerProf.HighHeal || partnerProf.AntiDive:
		add("反手保护")
		add("拉扯持续输出")
	case selfProf.Poke && partnerProf.Poke:
		add("双长手消耗")
		add("压血控资源")
	case selfProf.Dive && partnerProf.Dive:
		add("双突进越塔")
		add("中野强势联动")
	}

	if (selfProf.PhysicalPct >= 65 && partnerProf.MagicPct >= 65) || (selfProf.MagicPct >= 65 && partnerProf.PhysicalPct >= 65) {
		add("物法混伤难针对")
	} else if partnerProf.Tank && !selfProf.Tank {
		add("前排承伤护航")
	}
	if len(tags) < 2 {
		if (selfPos == "adc" && partnerPos == "support") || (selfPos == "support" && partnerPos == "adc") {
			add("下路协同换血")
		} else if selfPos == "jungle" || partnerPos == "jungle" {
			add("控河道联动支援")
		} else {
			add("集火配合击杀")
		}
	}
	return tags
}

// 敌方打野与游走核心威胁节奏分类表（纯静态先验，0 额外网络请求）。
var (
	earlyGankThreatChamps = map[int64]bool{
		5: true, 19: true, 20: true, 59: true, 60: true, 64: true, 76: true,
		80: true, 91: true, 106: true, 200: true, 203: true, 233: true, 234: true, 421: true,
	}
	stealthGankThreatChamps = map[int64]bool{
		28: true, 29: true, 35: true, 107: true,
	}
	level6LockEngageThreatChamps = map[int64]bool{
		3: true, 4: true, 9: true, 32: true, 33: true, 54: true, 56: true,
		57: true, 62: true, 72: true, 98: true, 113: true, 120: true, 131: true,
		141: true, 154: true, 163: true, 254: true,
	}
	farmingScalingJunglers = map[int64]bool{
		11: true, 30: true, 63: true, 102: true, 104: true, 143: true, 245: true, 427: true, 876: true,
	}
)

func buildTacticsEnemyThreat(
	provider *championProvider,
	enemyChampionID int64,
	myPos string,
	effectiveEnemyIDs []int64,
) *tacticsEnemyThreat {
	ids := dedupePositiveIDs(effectiveEnemyIDs)
	if len(ids) == 0 {
		return nil
	}
	enemyLanes := inferTeamMemberLanes(ids, enemyChampionID, myPos)

	// 1. 优先识别敌方打野（分路推断为 jungle 或打野先验 >= 0.45）。
	var threatID int64
	var threatPos string
	bestJungleProb := 0.0
	for _, id := range ids {
		lane := enemyLanes[id]
		jgProb := championLanePriors[id][1]
		if lane == "jungle" || jgProb >= 0.45 {
			if lane == "jungle" {
				jgProb += 1.0
			}
			if jgProb > bestJungleProb {
				bestJungleProb = jgProb
				threatID = id
				threatPos = "jungle"
			}
		}
	}

	// 2. 若敌方打野尚未明朗，次选游走/强开团威胁最高的非本路敌方英雄（或全局强开团/强游走威胁者）。
	if threatID == 0 {
		bestScore := 0
		for _, id := range ids {
			if id == enemyChampionID && len(ids) > 1 {
				continue
			}
			prof, ok := championCombatProfileFor(id)
			if !ok {
				continue
			}
			score := 0
			if level6LockEngageThreatChamps[id] || earlyGankThreatChamps[id] || stealthGankThreatChamps[id] {
				score += 4
			}
			if prof.Engage {
				score += 3
			}
			if prof.Dive {
				score += 2
			}
			if prof.HardCC {
				score += 1
			}
			if id == enemyChampionID {
				// 仅见 1 名对位英雄且非打野时，只有具备显著游走/强开团特征才展示威胁卡，避免把普通静发育英雄硬凑成防抓威胁。
				if score < 5 {
					continue
				}
			}
			if score > bestScore && score >= 3 {
				bestScore = score
				threatID = id
				threatPos = enemyLanes[id]
				if threatPos == "" {
					threatPos = championPrimaryLane(id)
				}
			}
		}
	}

	if threatID == 0 {
		return nil
	}
	threatTags, responseTips := classifyEnemyThreatTags(threatID, threatPos)
	return &tacticsEnemyThreat{
		ChampionID:   threatID,
		ChampionName: championDisplayName(provider, threatID),
		Position:     threatPos,
		ThreatTags:   threatTags,
		ResponseTips: responseTips,
	}
}

func classifyEnemyThreatTags(championID int64, pos string) ([]string, []string) {
	switch {
	case stealthGankThreatChamps[championID]:
		return []string{"隐身绕后", "抓单爆发"}, []string{"河道早插真眼", "残血慎独行过河"}
	case earlyGankThreatChamps[championID]:
		return []string{"前期早抓", "野区入侵"}, []string{"河道早做视野", "前期慎压过河"}
	case level6LockEngageThreatChamps[championID]:
		return []string{"6级强锁头", "远距开团"}, []string{"留闪现防大招", "团战保持分散"}
	case farmingScalingJunglers[championID]:
		return []string{"高效刷野", "中后期团战强"}, []string{"前期控河蟹入侵", "团战优先集火限制"}
	}
	prof, _ := championCombatProfileFor(championID)
	switch {
	case prof.Engage && prof.HardCC:
		return []string{"强开留人", "游走支援"}, []string{"河道做好视野", "保留位移防先手"}
	case prof.Dive:
		return []string{"强突进切入", "边路抓单"}, []string{"留意消失信号", "留反手控与保命"}
	case pos == "jungle":
		return []string{"野区控节奏", "抓边联动"}, []string{"河道早做视野", "兵线过河控好退路"}
	default:
		return []string{"支援游走", "先手控制"}, []string{"留意地图动向", "团战保持安全站位"}
	}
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

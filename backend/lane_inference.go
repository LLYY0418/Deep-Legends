package main

import (
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// laneInferenceProbFloor 防止单条低频分路概率取对数时趋于负无穷。
	laneInferenceProbFloor = 0.005
	// laneInferenceMinLaneProb 未锁满 5 人时，非惩戒固定英雄输出推断分路的最低先验门槛。
	laneInferenceMinLaneProb = 0.05
	// laneInferenceDisambigRatio 未锁满 5 人时，最优分配相对任何改变该英雄分路的合法次优分配的最低似然比。
	laneInferenceDisambigRatio = 1.8
	// smiteSpellID 召唤师技能「惩戒」ID。
	smiteSpellID int64 = 11
)

var (
	// canonicalInferenceLanes 为联合分路推断使用的规范五分路顺序。
	canonicalInferenceLanes = [5]string{"top", "jungle", "mid", "adc", "support"}
	// laneInferenceDisambigLogRatio 是 log(1.8) 消歧门限常量。
	laneInferenceDisambigLogRatio = math.Log(laneInferenceDisambigRatio)
)

// championLanePriors 内置覆盖全部 173 个英雄（与 bundledChampionNames() 正数 ID 严格一致）
// 在 [top, jungle, mid, adc, support] 五分路上的先验分布，确保冷启动 0 网络请求即可 0ms 推断。
var championLanePriors = map[int64][5]float64{
	1:   {0.02, 0.00, 0.72, 0.01, 0.25}, // 黑暗之女 安妮
	2:   {0.82, 0.16, 0.01, 0.00, 0.01}, // 狂战士 奥拉夫
	3:   {0.05, 0.00, 0.78, 0.01, 0.16}, // 正义巨像 加里奥
	4:   {0.07, 0.00, 0.88, 0.03, 0.02}, // 卡牌大师 崔斯特
	5:   {0.04, 0.94, 0.01, 0.00, 0.01}, // 德邦总管 赵信
	6:   {0.93, 0.02, 0.04, 0.00, 0.01}, // 无畏战车 厄加特
	7:   {0.02, 0.00, 0.85, 0.01, 0.12}, // 诡术妖姬 乐芙兰
	8:   {0.42, 0.00, 0.56, 0.01, 0.01}, // 猩红收割者 弗拉基米尔
	9:   {0.02, 0.84, 0.02, 0.00, 0.12}, // 远古恐惧 费德提克
	10:  {0.82, 0.00, 0.16, 0.01, 0.01}, // 正义天使 凯尔
	11:  {0.02, 0.96, 0.02, 0.00, 0.00}, // 无极剑圣 易
	12:  {0.02, 0.01, 0.01, 0.00, 0.96}, // 牛头酋长 阿利斯塔
	13:  {0.22, 0.00, 0.76, 0.01, 0.01}, // 符文法师 瑞兹
	14:  {0.89, 0.03, 0.05, 0.00, 0.03}, // 亡灵战神 赛恩
	15:  {0.01, 0.00, 0.01, 0.98, 0.00}, // 战争女神 希维尔
	16:  {0.02, 0.00, 0.01, 0.00, 0.97}, // 众星之子 索拉卡
	17:  {0.76, 0.12, 0.03, 0.01, 0.08}, // 迅捷斥候 提莫
	18:  {0.02, 0.00, 0.30, 0.68, 0.00}, // 麦林炮手 崔丝塔娜
	19:  {0.52, 0.46, 0.01, 0.00, 0.01}, // 祖安怒兽 沃里克
	20:  {0.01, 0.91, 0.06, 0.00, 0.02}, // 雪原双子 努努和威朗普
	21:  {0.00, 0.00, 0.01, 0.96, 0.03}, // 赏金猎人 厄运小姐
	22:  {0.00, 0.00, 0.01, 0.84, 0.15}, // 寒冰射手 艾希
	23:  {0.88, 0.03, 0.09, 0.00, 0.00}, // 蛮族之王 泰达米尔
	24:  {0.78, 0.20, 0.01, 0.00, 0.01}, // 武器大师 贾克斯
	25:  {0.01, 0.16, 0.11, 0.00, 0.72}, // 堕落天使 莫甘娜
	26:  {0.02, 0.00, 0.19, 0.01, 0.78}, // 时光守护者 基兰
	27:  {0.86, 0.02, 0.10, 0.00, 0.02}, // 炼金术士 辛吉德
	28:  {0.01, 0.98, 0.01, 0.00, 0.00}, // 痛苦之拥 伊芙琳
	29:  {0.00, 0.04, 0.01, 0.84, 0.11}, // 瘟疫之源 图奇
	30:  {0.01, 0.78, 0.06, 0.14, 0.01}, // 死亡颂唱者 卡尔萨斯
	31:  {0.76, 0.04, 0.16, 0.01, 0.03}, // 虚空恐惧 科加斯
	32:  {0.01, 0.82, 0.01, 0.00, 0.16}, // 殇之木乃伊 阿木木
	33:  {0.03, 0.95, 0.01, 0.00, 0.01}, // 披甲龙龟 拉莫斯
	34:  {0.06, 0.00, 0.89, 0.01, 0.04}, // 冰晶凤凰 艾尼维亚
	35:  {0.03, 0.72, 0.01, 0.00, 0.24}, // 恶魔小丑 萨科
	36:  {0.86, 0.12, 0.01, 0.00, 0.01}, // 祖安狂人 蒙多医生
	37:  {0.00, 0.00, 0.01, 0.01, 0.98}, // 琴瑟仙女 娑娜
	38:  {0.04, 0.00, 0.96, 0.00, 0.00}, // 虚空行者 卡萨丁
	39:  {0.56, 0.00, 0.43, 0.01, 0.00}, // 刀锋舞者 艾瑞莉娅
	40:  {0.01, 0.00, 0.01, 0.00, 0.98}, // 风暴之怒 迦娜
	41:  {0.90, 0.00, 0.09, 0.00, 0.01}, // 海洋之灾 普朗克
	42:  {0.02, 0.00, 0.44, 0.54, 0.00}, // 英勇投弹手 库奇
	43:  {0.07, 0.00, 0.16, 0.01, 0.76}, // 天启者 卡尔玛
	44:  {0.02, 0.03, 0.00, 0.00, 0.95}, // 瓦洛兰之盾 塔里克
	45:  {0.01, 0.00, 0.76, 0.14, 0.09}, // 邪恶小法师 维迦
	48:  {0.55, 0.43, 0.01, 0.00, 0.01}, // 巨魔之王 特朗德尔
	50:  {0.08, 0.00, 0.30, 0.18, 0.44}, // 诺克萨斯统领 斯维因
	51:  {0.01, 0.00, 0.02, 0.97, 0.00}, // 皮城女警 凯特琳
	53:  {0.01, 0.00, 0.01, 0.00, 0.98}, // 蒸汽机器人 布里茨
	54:  {0.80, 0.03, 0.11, 0.00, 0.06}, // 熔岩巨兽 墨菲特
	55:  {0.02, 0.00, 0.97, 0.01, 0.00}, // 不祥之刃 卡特琳娜
	56:  {0.03, 0.95, 0.02, 0.00, 0.00}, // 永恒梦魇 魔腾
	57:  {0.17, 0.30, 0.01, 0.00, 0.52}, // 扭曲树精 茂凯
	58:  {0.91, 0.01, 0.07, 0.00, 0.01}, // 荒漠屠夫 雷克顿
	59:  {0.03, 0.94, 0.01, 0.00, 0.02}, // 德玛西亚皇子 嘉文四世
	60:  {0.01, 0.72, 0.02, 0.00, 0.25}, // 蜘蛛女皇 伊莉丝
	61:  {0.00, 0.00, 0.96, 0.01, 0.03}, // 发条魔灵 奥莉安娜
	62:  {0.32, 0.66, 0.01, 0.00, 0.01}, // 齐天大圣 孙悟空
	63:  {0.01, 0.24, 0.14, 0.07, 0.54}, // 复仇焰魂 布兰德
	64:  {0.04, 0.94, 0.02, 0.00, 0.00}, // 盲僧 李青
	67:  {0.34, 0.00, 0.02, 0.64, 0.00}, // 暗夜猎手 薇恩
	68:  {0.80, 0.02, 0.10, 0.00, 0.08}, // 机械公敌 兰博
	69:  {0.24, 0.00, 0.70, 0.06, 0.00}, // 魔蛇之拥 卡西奥佩娅
	72:  {0.11, 0.88, 0.00, 0.00, 0.01}, // 上古领主 斯卡纳
	74:  {0.44, 0.00, 0.30, 0.08, 0.18}, // 大发明家 黑默丁格
	75:  {0.86, 0.04, 0.09, 0.00, 0.01}, // 沙漠死神 内瑟斯
	76:  {0.04, 0.92, 0.01, 0.00, 0.03}, // 狂野女猎手 奈德丽
	77:  {0.27, 0.72, 0.01, 0.00, 0.00}, // 兽灵行者 乌迪尔
	78:  {0.21, 0.34, 0.01, 0.00, 0.44}, // 圣锤之毅 波比
	79:  {0.45, 0.35, 0.15, 0.00, 0.05}, // 酒桶 古拉加斯
	80:  {0.24, 0.28, 0.14, 0.00, 0.34}, // 不屈之枪 潘森
	81:  {0.01, 0.00, 0.02, 0.97, 0.00}, // 探险家 伊泽瑞尔
	82:  {0.90, 0.06, 0.03, 0.00, 0.01}, // 铁铠冥魂 莫德凯撒
	83:  {0.90, 0.06, 0.04, 0.00, 0.00}, // 牧魂人 约里克
	84:  {0.21, 0.00, 0.78, 0.00, 0.01}, // 离群之刺 阿卡丽
	85:  {0.86, 0.00, 0.11, 0.01, 0.02}, // 狂暴之心 凯南
	86:  {0.88, 0.02, 0.09, 0.00, 0.01}, // 德玛西亚之力 盖伦
	89:  {0.01, 0.01, 0.00, 0.00, 0.98}, // 曙光女神 蕾欧娜
	90:  {0.03, 0.00, 0.95, 0.01, 0.01}, // 虚空先知 玛尔扎哈
	91:  {0.02, 0.42, 0.56, 0.00, 0.00}, // 刀锋之影 泰隆
	92:  {0.93, 0.03, 0.04, 0.00, 0.00}, // 放逐之刃 锐雯
	96:  {0.01, 0.00, 0.05, 0.94, 0.00}, // 深渊巨口 克格莫
	98:  {0.82, 0.03, 0.01, 0.00, 0.14}, // 暮光之眼 慎
	99:  {0.01, 0.00, 0.42, 0.03, 0.54}, // 光辉女郎 拉克丝
	101: {0.00, 0.00, 0.42, 0.02, 0.56}, // 远古巫灵 泽拉斯
	102: {0.05, 0.94, 0.01, 0.00, 0.00}, // 龙血武姬 希瓦娜
	103: {0.01, 0.00, 0.97, 0.00, 0.02}, // 九尾妖狐 阿狸
	104: {0.03, 0.95, 0.02, 0.00, 0.00}, // 法外狂徒 格雷福斯
	105: {0.03, 0.01, 0.96, 0.00, 0.00}, // 潮汐海灵 菲兹
	106: {0.52, 0.46, 0.01, 0.00, 0.01}, // 不灭狂雷 沃利贝尔
	107: {0.15, 0.84, 0.00, 0.00, 0.01}, // 傲之追猎者 雷恩加尔
	110: {0.09, 0.00, 0.05, 0.86, 0.00}, // 惩戒之箭 韦鲁斯
	111: {0.01, 0.01, 0.01, 0.00, 0.97}, // 深海泰坦 诺提勒斯
	112: {0.06, 0.00, 0.88, 0.05, 0.01}, // 奥术先驱 维克托
	113: {0.06, 0.93, 0.00, 0.00, 0.01}, // 北地之怒 瑟庄妮
	114: {0.97, 0.01, 0.02, 0.00, 0.00}, // 无双剑姬 菲奥娜
	115: {0.01, 0.00, 0.43, 0.52, 0.04}, // 爆破鬼才 吉格斯
	117: {0.02, 0.00, 0.01, 0.00, 0.97}, // 仙灵女巫 璐璐
	119: {0.02, 0.00, 0.01, 0.97, 0.00}, // 荣耀行刑官 德莱文
	120: {0.02, 0.98, 0.00, 0.00, 0.00}, // 战争之影 赫卡里姆
	121: {0.01, 0.98, 0.01, 0.00, 0.00}, // 虚空掠夺者 卡兹克
	122: {0.92, 0.05, 0.01, 0.01, 0.01}, // 诺克萨斯之手 德莱厄斯
	126: {0.72, 0.02, 0.25, 0.01, 0.00}, // 未来守护者 杰斯
	127: {0.04, 0.00, 0.91, 0.00, 0.05}, // 冰霜女巫 丽桑卓
	131: {0.02, 0.62, 0.36, 0.00, 0.00}, // 皎月女神 黛安娜
	133: {0.86, 0.01, 0.10, 0.02, 0.01}, // 德玛西亚之翼 奎因
	134: {0.01, 0.00, 0.94, 0.04, 0.01}, // 暗黑元首 辛德拉
	136: {0.05, 0.00, 0.86, 0.08, 0.01}, // 铸星龙王 奥瑞利安·索尔
	141: {0.02, 0.97, 0.01, 0.00, 0.00}, // 影流之镰 凯隐
	142: {0.00, 0.00, 0.86, 0.01, 0.13}, // 暮光星灵 佐伊
	143: {0.00, 0.34, 0.05, 0.01, 0.60}, // 荆棘之兴 婕拉
	145: {0.01, 0.00, 0.03, 0.96, 0.00}, // 虚空之女 卡莎
	147: {0.00, 0.00, 0.14, 0.22, 0.64}, // 星籁歌姬 萨勒芬妮
	150: {0.97, 0.00, 0.02, 0.01, 0.00}, // 迷失之牙 纳尔
	154: {0.20, 0.72, 0.02, 0.00, 0.06}, // 生化魔人 扎克
	157: {0.22, 0.01, 0.64, 0.13, 0.00}, // 疾风剑豪 亚索
	161: {0.00, 0.00, 0.36, 0.02, 0.62}, // 虚空之眼 维克兹
	163: {0.01, 0.42, 0.56, 0.00, 0.01}, // 岩雀 塔莉垭
	164: {0.88, 0.02, 0.01, 0.00, 0.09}, // 青钢影 卡蜜尔
	166: {0.20, 0.00, 0.78, 0.02, 0.00}, // 影哨 阿克尚
	200: {0.02, 0.97, 0.01, 0.00, 0.00}, // 虚空女皇 卑尔维斯
	201: {0.01, 0.00, 0.00, 0.00, 0.99}, // 弗雷尔卓德之心 布隆
	202: {0.00, 0.00, 0.02, 0.97, 0.01}, // 戏命师 烬
	203: {0.01, 0.95, 0.01, 0.03, 0.00}, // 永猎双子 千珏
	221: {0.01, 0.00, 0.03, 0.96, 0.00}, // 祖安花火 泽丽
	222: {0.00, 0.00, 0.01, 0.99, 0.00}, // 暴走萝莉 金克丝
	223: {0.52, 0.00, 0.01, 0.01, 0.46}, // 河流之王 塔姆
	233: {0.06, 0.93, 0.01, 0.00, 0.00}, // 狂厄蔷薇 贝蕾亚
	234: {0.03, 0.94, 0.03, 0.00, 0.00}, // 破败之王 佛耶戈
	235: {0.01, 0.00, 0.00, 0.15, 0.84}, // 涤魂圣枪 赛娜
	236: {0.03, 0.00, 0.35, 0.60, 0.02}, // 圣枪游侠 卢锡安
	238: {0.02, 0.24, 0.74, 0.00, 0.00}, // 影流之主 劫
	240: {0.92, 0.01, 0.07, 0.00, 0.00}, // 暴怒骑士 克烈
	245: {0.01, 0.58, 0.40, 0.00, 0.01}, // 时间刺客 艾克
	246: {0.01, 0.23, 0.76, 0.00, 0.00}, // 元素女皇 奇亚娜
	254: {0.02, 0.97, 0.01, 0.00, 0.00}, // 皮城执法官 蔚
	266: {0.92, 0.04, 0.02, 0.01, 0.01}, // 暗裔剑魔 亚托克斯
	267: {0.00, 0.00, 0.01, 0.00, 0.99}, // 唤潮鲛姬 娜美
	268: {0.04, 0.00, 0.95, 0.01, 0.00}, // 沙漠皇帝 阿兹尔
	350: {0.01, 0.00, 0.00, 0.00, 0.99}, // 魔法猫咪 悠米
	360: {0.01, 0.00, 0.01, 0.98, 0.00}, // 沙漠玫瑰 莎弥拉
	412: {0.01, 0.00, 0.01, 0.00, 0.98}, // 魂锁典狱长 锤石
	420: {0.97, 0.00, 0.02, 0.00, 0.01}, // 海兽祭司 俄洛伊
	421: {0.15, 0.84, 0.01, 0.00, 0.00}, // 虚空遁地兽 雷克塞
	427: {0.01, 0.95, 0.01, 0.00, 0.03}, // 翠神 艾翁
	429: {0.04, 0.00, 0.01, 0.95, 0.00}, // 复仇之矛 卡莉丝塔
	432: {0.01, 0.00, 0.01, 0.00, 0.98}, // 星界游神 巴德
	497: {0.01, 0.00, 0.01, 0.00, 0.98}, // 幻翎 洛
	498: {0.00, 0.00, 0.01, 0.99, 0.00}, // 逆羽 霞
	516: {0.95, 0.01, 0.01, 0.00, 0.03}, // 山隐之焰 奥恩
	517: {0.10, 0.18, 0.64, 0.00, 0.08}, // 解脱者 塞拉斯
	518: {0.04, 0.01, 0.44, 0.01, 0.50}, // 万花通灵 妮蔻
	523: {0.01, 0.00, 0.01, 0.98, 0.00}, // 残月之肃 厄斐琉斯
	526: {0.01, 0.03, 0.00, 0.00, 0.96}, // 镕铁少女 芮尔
	555: {0.01, 0.00, 0.04, 0.00, 0.95}, // 血港鬼影 派克
	711: {0.01, 0.00, 0.95, 0.00, 0.04}, // 愁云使者 薇古丝
	777: {0.42, 0.01, 0.56, 0.01, 0.00}, // 封魔剑魂 永恩
	799: {0.78, 0.14, 0.08, 0.00, 0.00}, // 铁血狼母 安蓓萨
	800: {0.01, 0.00, 0.64, 0.09, 0.26}, // 流光镜影 梅尔
	804: {0.04, 0.00, 0.05, 0.90, 0.01}, // 不破之誓 芸阿娜
	805: {0.04, 0.20, 0.75, 0.00, 0.01}, // 灰烬驱魔人 洛克
	875: {0.88, 0.01, 0.05, 0.00, 0.06}, // 腕豪 瑟提
	876: {0.04, 0.95, 0.01, 0.00, 0.00}, // 含羞蓓蕾 莉莉娅
	887: {0.78, 0.20, 0.02, 0.00, 0.00}, // 灵罗娃娃 格温
	888: {0.00, 0.00, 0.01, 0.00, 0.99}, // 炼金男爵 烈娜塔
	893: {0.36, 0.00, 0.62, 0.01, 0.01}, // 双界灵兔 阿萝拉
	895: {0.03, 0.00, 0.01, 0.96, 0.00}, // 不羁之悦 尼菈
	897: {0.95, 0.00, 0.04, 0.00, 0.01}, // 纳祖芒荣耀 奎桑提
	901: {0.08, 0.00, 0.18, 0.74, 0.00}, // 炽炎雏龙 斯莫德
	902: {0.00, 0.00, 0.01, 0.00, 0.99}, // 明烛 米利欧
	904: {0.80, 0.17, 0.03, 0.00, 0.00}, // 不落魔锋 亚恒
	910: {0.01, 0.00, 0.72, 0.11, 0.16}, // 异画师 彗
	950: {0.04, 0.56, 0.40, 0.00, 0.00}, // 百裂冥犬 纳亚菲利
}

// normalizeCanonicalLane 将各类分路字符串规范化为 top / jungle / mid / adc / support；
// 无法识别或非五分路（如 OTHER / 空串）返回空串。
func normalizeCanonicalLane(value string) string {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "TOP":
		return "top"
	case "JUNGLE", "JUG", "JUN":
		return "jungle"
	case "MIDDLE", "MID":
		return "mid"
	case "BOTTOM", "BOT", "ADC":
		return "adc"
	case "SUPPORT", "UTILITY", "SUP":
		return "support"
	default:
		return ""
	}
}

func canonicalLaneIndex(lane string) int {
	switch lane {
	case "top":
		return 0
	case "jungle":
		return 1
	case "mid":
		return 2
	case "adc":
		return 3
	case "support":
		return 4
	default:
		return -1
	}
}

// shouldInferEnemyLanes 判断当前阶段与模式/地图是否适用 5v5 召唤师峡谷分路推断。
// 大乱斗（MapID==12）、海斗、斗魂（MapID==30）等非峡谷模式一律跳过，不乱猜分路。
func shouldInferEnemyLanes(phase string, mapID, queueID int64, gameMode string) bool {
	switch phase {
	case "ChampSelect", "GameStart", "InProgress", "Reconnect":
	default:
		return false
	}
	if mapID == 12 || mapID == 30 || mapID == 21 {
		return false
	}
	if mapID != 0 && mapID != 11 {
		return false
	}
	mode := strings.ToUpper(strings.TrimSpace(gameMode))
	if isARAMFamilyGameMode(mode) || isArenaQueue(queueID, mode) || mode == "NEXUSBLITZ" || mode == "TFT" {
		return false
	}
	if queueID > 0 {
		if def, ok := supportedQueueDefinition(queueID); ok {
			switch def.ModeGroup {
			case "aram", "hextech-aram", "arena", "nexus-blitz", "other":
				return false
			}
		}
		if champSelectQueueOverride(queueID, mode) == "aram" {
			return false
		}
	}
	return true
}

// shouldInferChampSelectLiteEnemyLanes 判断选人快速通道会话是否应执行 5v5 峡谷分路推断。
func shouldInferChampSelectLiteEnemyLanes(session lcuChampSelectSession) bool {
	if session.BenchEnabled {
		return false
	}
	return shouldInferEnemyLanes("ChampSelect", 0, session.QueueID, "")
}

// cachedChampionLaneSharesLookup 返回零网络请求的进程内 OP.GG 分路内存缓存查询闭包；
// 当 app 或 championProvider 尚未初始化时返回 nil，避免额外分配与网络初始化。
func (a *app) cachedChampionLaneSharesLookup() func(championID int64) (map[string]float64, bool) {
	if a == nil || a.champions == nil {
		return nil
	}
	return a.champions.lookupCachedChampionLaneShares
}

// lookupCachedChampionLaneShares 仅从 championProvider 的进程内存缓存读取已存在的 OP.GG 排位分路率，
// 严禁发起任何网络请求、磁盘读取或等待在途 flight，确保 0ms 响应。
func (p *championProvider) lookupCachedChampionLaneShares(championID int64) (map[string]float64, bool) {
	if p == nil || p.cache == nil || championID <= 0 {
		return nil, false
	}
	champIDStr := strconv.FormatInt(championID, 10)
	v1Marker := "/champions/ranked/" + champIDStr + "/"
	type cacheCandidate struct {
		key       string
		fresh     bool
		fetchedAt time.Time
		data      []byte
	}
	c := p.cache
	now := c.cacheNow()
	c.mu.Lock()
	var candidates []cacheCandidate
	for key, entry := range c.entries {
		if len(entry.Data) == 0 {
			continue
		}
		matched := false
		if strings.HasPrefix(key, "v3|opgg-detail|ranked|") {
			parts := strings.Split(key, "|")
			matched = len(parts) >= 8 && parts[4] == champIDStr
		} else if strings.HasPrefix(key, "v1|"+opggChampionHost+"|") && strings.Contains(key, v1Marker) {
			matched = true
		}
		if !matched {
			continue
		}
		fresh := now.Before(entry.ExpiresAt)
		usable := fresh || now.Before(entry.StaleUntil)
		if !usable {
			continue
		}
		candidates = append(candidates, cacheCandidate{
			key:       key,
			fresh:     fresh,
			fetchedAt: entry.FetchedAt,
			data:      append([]byte(nil), entry.Data...),
		})
	}
	c.mu.Unlock()
	if len(candidates) == 0 {
		return nil, false
	}
	// 优先选择未过期且抓取时间最新的内存缓存，键值兜底保证确定性。
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].fresh != candidates[j].fresh {
			return candidates[i].fresh
		}
		if !candidates[i].fetchedAt.Equal(candidates[j].fetchedAt) {
			return candidates[i].fetchedAt.After(candidates[j].fetchedAt)
		}
		return candidates[i].key < candidates[j].key
	})
	for _, candidate := range candidates {
		if shares, ok := extractOPGGChampionLaneShares(candidate.data, int(championID)); ok {
			return shares, true
		}
	}
	return nil, false
}

// extractOPGGChampionLaneShares 复用 champion_lanes.go 的 OP.GG summary.positions 口径解析五分路概率。
func extractOPGGChampionLaneShares(raw []byte, championID int) (map[string]float64, bool) {
	var payload opggStructuredDetail
	if json.Unmarshal(raw, &payload) != nil {
		return nil, false
	}
	if payload.Data.Summary.ID != 0 && payload.Data.Summary.ID != championID {
		return nil, false
	}
	if len(payload.Data.Summary.Positions) == 0 {
		return nil, false
	}
	totalPlay := payload.Data.Summary.AverageStats.Play
	if totalPlay <= 0 {
		for _, row := range payload.Data.Summary.Positions {
			if row.Stats.Play > 0 {
				totalPlay += row.Stats.Play
			}
		}
	}
	shares := make(map[string]float64, len(payload.Data.Summary.Positions))
	for _, row := range payload.Data.Summary.Positions {
		lane := normalizeCanonicalLane(row.Name)
		if lane == "" {
			continue
		}
		rate := row.Stats.RoleRate
		if rate == 0 && row.Stats.Play > 0 && totalPlay > 0 {
			rate = float64(row.Stats.Play) / float64(totalPlay)
		}
		if math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 || rate > 1 {
			continue
		}
		shares[lane] += rate
	}
	if len(shares) == 0 {
		return nil, false
	}
	return shares, true
}

// championPrimaryLane 返回指定英雄在内置 173 英雄五分路先验表中概率最高的主分路（未收录返回空串）。
func championPrimaryLane(championID int64) string {
	prior, ok := championLanePriors[championID]
	if !ok {
		return ""
	}
	bestIdx := -1
	bestProb := 0.0
	for i, prob := range prior {
		if prob > bestProb {
			bestProb = prob
			bestIdx = i
		}
	}
	if bestIdx < 0 || bestProb <= 0 {
		return ""
	}
	return canonicalInferenceLanes[bestIdx]
}

// resolveChampionLaneDistribution 获取单个英雄的五分路概率分布：
// 优先使用进程内存缓存的 OP.GG 分路率，缺失或无效时回退至内置 173 英雄先验表；
// 若未来新英雄尚未收录于先验表，则回退均匀分布（确保未锁满 5 人时绝不盲猜）。
func resolveChampionLaneDistribution(championID int64, lookupCachedShares func(championID int64) (map[string]float64, bool)) [5]float64 {
	if lookupCachedShares != nil {
		if rawShares, ok := lookupCachedShares(championID); ok && len(rawShares) > 0 {
			var dist [5]float64
			hasPositive := false
			for rawLane, rate := range rawShares {
				idx := canonicalLaneIndex(normalizeCanonicalLane(rawLane))
				if idx < 0 || math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 {
					continue
				}
				dist[idx] += rate
				hasPositive = true
			}
			if hasPositive {
				return dist
			}
		}
	}
	if prior, ok := championLanePriors[championID]; ok {
		return prior
	}
	return [5]float64{0.2, 0.2, 0.2, 0.2, 0.2}
}

type laneInferenceSlot struct {
	index        int
	championID   int64
	locked       bool
	explicitLane int // -1 表示未给定明确分路
	hasSmite     bool
}

type laneAssignmentCandidate struct {
	lanes [5]int
	score float64
}

// solveEnemyLaneAssignments 对敌方槽位执行联合无冲突五分路推断，返回 slot.index -> 规范分路名。
// 约束与门限严格按 R337 P1 规程执行：
//  1. 敌方人数 > 5 或已锁人数为 0 / > 5 时直接跳过；
//  2. 已有明确分路的敌方槽位占据该分路参与冲突消除，但不在结果中覆盖其 Position；
//  3. 仅在 GameStart/InProgress/Reconnect 阶段对携带惩戒且无明确分路的已锁敌方槽位固定 jungle；
//  4. 对剩余已锁敌方英雄在剩余分路上穷举无冲突分配（最多 5!=120 种），最大化 Σ log(max(p, 0.005))；
//  5. 锁满 5 人直接输出最优分配；未锁满 5 人时仅当 p >= 0.05 且最优总分相对所有 lane(i)!=L
//     合法次优分配的最大分差 >= log(1.8)（或惩戒固定）时才输出。
func solveEnemyLaneAssignments(phase string, enemies []laneInferenceSlot, lookupCachedShares func(championID int64) (map[string]float64, bool)) map[int]string {
	if len(enemies) == 0 || len(enemies) > 5 {
		return nil
	}
	lockedCount := 0
	for _, slot := range enemies {
		if slot.locked && slot.championID > 0 {
			lockedCount++
		}
	}
	if lockedCount == 0 || lockedCount > 5 {
		return nil
	}

	var usedLanes [5]bool
	// 规则 a：已有明确分路的敌方槽位固定占据对应分路，不输出 InferredPosition。
	for _, slot := range enemies {
		if slot.explicitLane >= 0 {
			usedLanes[slot.explicitLane] = true
		}
	}

	result := make(map[int]string, lockedCount)
	allowSmitePin := phase == "GameStart" || phase == "InProgress" || phase == "Reconnect"
	smitePinnedSlotPos := -1
	if allowSmitePin && !usedLanes[1] {
		// 规则 b：若存在携带惩戒且尚无明确分路的已锁敌方英雄，固定其中打野先验最高者为 jungle。
		bestJungleProb := -1.0
		for pos, slot := range enemies {
			if !slot.locked || slot.championID <= 0 || slot.explicitLane >= 0 || !slot.hasSmite {
				continue
			}
			dist := resolveChampionLaneDistribution(slot.championID, lookupCachedShares)
			if dist[1] > bestJungleProb {
				bestJungleProb = dist[1]
				smitePinnedSlotPos = pos
			}
		}
		if smitePinnedSlotPos >= 0 {
			usedLanes[1] = true
			result[enemies[smitePinnedSlotPos].index] = canonicalInferenceLanes[1]
		}
	}

	unpinnedSlots := make([]laneInferenceSlot, 0, lockedCount)
	unpinnedDists := make([][5]float64, 0, lockedCount)
	for pos, slot := range enemies {
		if !slot.locked || slot.championID <= 0 || slot.explicitLane >= 0 || pos == smitePinnedSlotPos {
			continue
		}
		unpinnedSlots = append(unpinnedSlots, slot)
		unpinnedDists = append(unpinnedDists, resolveChampionLaneDistribution(slot.championID, lookupCachedShares))
	}
	if len(unpinnedSlots) == 0 {
		return result
	}

	remainingLanes := make([]int, 0, 5)
	for laneIdx := 0; laneIdx < 5; laneIdx++ {
		if !usedLanes[laneIdx] {
			remainingLanes = append(remainingLanes, laneIdx)
		}
	}
	m := len(unpinnedSlots)
	r := len(remainingLanes)
	if m > r {
		return result
	}

	// 预计算每个待推断英雄在各剩余分路上的对数得分。
	var logScores [5][5]float64
	for i := 0; i < m; i++ {
		for _, laneIdx := range remainingLanes {
			prob := unpinnedDists[i][laneIdx]
			if prob < laneInferenceProbFloor {
				prob = laneInferenceProbFloor
			}
			logScores[i][laneIdx] = math.Log(prob)
		}
	}

	// 穷举全部无冲突合法分配（最多 5! = 120 种）。
	allAssignments := make([]laneAssignmentCandidate, 0, 120)
	var currentAssign [5]int
	var laneTaken [5]bool
	var dfs func(idx int, score float64)
	dfs = func(idx int, score float64) {
		if idx == m {
			allAssignments = append(allAssignments, laneAssignmentCandidate{
				lanes: currentAssign,
				score: score,
			})
			return
		}
		for _, laneIdx := range remainingLanes {
			if laneTaken[laneIdx] {
				continue
			}
			laneTaken[laneIdx] = true
			currentAssign[idx] = laneIdx
			dfs(idx+1, score+logScores[idx][laneIdx])
			laneTaken[laneIdx] = false
		}
	}
	dfs(0, 0)
	if len(allAssignments) == 0 {
		return result
	}

	bestIdx := 0
	for i := 1; i < len(allAssignments); i++ {
		if allAssignments[i].score > allAssignments[bestIdx].score {
			bestIdx = i
		}
	}
	best := allAssignments[bestIdx]

	// 规则 d：敌方锁满 5 人直接输出最优无冲突分配；不足 5 人时应用概率与消歧门限。
	if lockedCount == 5 {
		for i, slot := range unpinnedSlots {
			result[slot.index] = canonicalInferenceLanes[best.lanes[i]]
		}
		return result
	}

	for i, slot := range unpinnedSlots {
		bestLaneIdx := best.lanes[i]
		if unpinnedDists[i][bestLaneIdx] < laneInferenceMinLaneProb {
			continue
		}
		hasAlt := false
		bestAltScore := math.Inf(-1)
		for _, candidate := range allAssignments {
			if candidate.lanes[i] == bestLaneIdx {
				continue
			}
			if !hasAlt || candidate.score > bestAltScore {
				bestAltScore = candidate.score
				hasAlt = true
			}
		}
		if hasAlt && (best.score-bestAltScore) < laneInferenceDisambigLogRatio {
			continue
		}
		result[slot.index] = canonicalInferenceLanes[bestLaneIdx]
	}
	return result
}

// inferEnemyLanePositions 对 gameplayLivePlayer 列表中的敌方已锁无分路玩家执行 0ms 联合分路推断，
// 结果仅写入 InferredPosition，绝不改写已有 Position 也不触及我方或未锁定敌方玩家。
func inferEnemyLanePositions(phase string, players []gameplayLivePlayer, lookupCachedShares func(championID int64) (map[string]float64, bool)) {
	for i := range players {
		players[i].InferredPosition = ""
		champID := players[i].ChampionID
		if champID <= 0 {
			champID = players[i].ChampionPickIntent
		}
		players[i].PrimaryPosition = championPrimaryLane(champID)
	}
	if len(players) == 0 {
		return
	}
	// 识别我方阵营：优先当前玩家所在 TeamID，其次任一显式标记 IsAlly 的玩家 TeamID。
	var myTeam int64
	for _, p := range players {
		if p.IsCurrent && p.TeamID > 0 {
			myTeam = p.TeamID
			break
		}
	}
	if myTeam == 0 {
		for _, p := range players {
			if p.IsAlly && p.TeamID > 0 {
				myTeam = p.TeamID
				break
			}
		}
	}
	if myTeam == 0 {
		hasTeam100, hasTeam200 := false, false
		for _, p := range players {
			if p.TeamID == 100 {
				hasTeam100 = true
			} else if p.TeamID == 200 {
				hasTeam200 = true
			}
		}
		if hasTeam100 && hasTeam200 {
			myTeam = 100
		}
	}

	enemies := make([]laneInferenceSlot, 0, 5)
	for i, p := range players {
		isAlly := p.IsCurrent || p.IsAlly || (myTeam > 0 && p.TeamID > 0 && p.TeamID == myTeam)
		if isAlly {
			continue
		}
		enemies = append(enemies, laneInferenceSlot{
			index:        i,
			championID:   p.ChampionID,
			locked:       p.ChampionLocked && p.ChampionID > 0,
			explicitLane: canonicalLaneIndex(normalizeCanonicalLane(p.Position)),
			hasSmite:     p.Spell1ID == smiteSpellID || p.Spell2ID == smiteSpellID,
		})
	}
	inferred := solveEnemyLaneAssignments(phase, enemies, lookupCachedShares)
	for idx, lane := range inferred {
		players[idx].InferredPosition = lane
	}
}

// inferChampSelectLiteEnemyLanes 对选人快速通道 champSelectLiteCell 列表中的敌方（Team==200）执行联合分路推断，
// 使 SSE 实时通道与 /api/gameplay/live 返回完全一致的 InferredPosition。
func inferChampSelectLiteEnemyLanes(cells []champSelectLiteCell, lookupCachedShares func(championID int64) (map[string]float64, bool)) {
	for i := range cells {
		cells[i].InferredPosition = ""
	}
	if len(cells) == 0 {
		return
	}
	enemies := make([]laneInferenceSlot, 0, 5)
	for i, cell := range cells {
		if cell.Team != 200 {
			continue
		}
		enemies = append(enemies, laneInferenceSlot{
			index:        i,
			championID:   cell.ChampionID,
			locked:       cell.Locked && cell.ChampionID > 0,
			explicitLane: canonicalLaneIndex(normalizeCanonicalLane(cell.AssignedPosition)),
			hasSmite:     cell.Spell1ID == smiteSpellID || cell.Spell2ID == smiteSpellID,
		})
	}
	inferred := solveEnemyLaneAssignments("ChampSelect", enemies, lookupCachedShares)
	for idx, lane := range inferred {
		cells[idx].InferredPosition = lane
	}
}

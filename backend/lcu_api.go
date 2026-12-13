package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	capabilityAvailable   = "available"
	capabilityPending     = "pending"
	capabilityUnsupported = "unsupported"
	capabilityFailed      = "failed"
	capabilityCanceled    = "canceled"
)

type EndpointCapability struct {
	FailureStatus  int                 `json:"failureStatus,omitempty"`
	HistoryStatus  string              `json:"historyStatus,omitempty"`
	RetryAfter     int                 `json:"retryAfter,omitempty"`
	Name           string              `json:"name"`
	Path           string              `json:"path"`
	State          string              `json:"state"`
	Count          int                 `json:"count"`
	Detail         string              `json:"detail,omitempty"`
	Attempts       []DataSourceAttempt `json:"attempts,omitempty"`
	FallbackReason string              `json:"fallbackReason,omitempty"`
}

type SummonerProfile struct {
	BackgroundSkinID       int64  `json:"backgroundSkinId,omitempty"`
	BackgroundSkinName     string `json:"backgroundSkinName,omitempty"`
	BackgroundSkinAugments string `json:"backgroundSkinAugments,omitempty"`
	Regalia                string `json:"regalia,omitempty"`
}

type LootItem struct {
	catalogRevision      string
	DataPending          bool   `json:"dataPending,omitempty"`
	Blank                bool   `json:"blank,omitempty"`
	LootID               string `json:"lootId"`
	LootName             string `json:"lootName,omitempty"`
	LocalizedName        string `json:"localizedName,omitempty"`
	DisplayName          string `json:"displayName,omitempty"`
	Category             string `json:"category,omitempty"`
	SkinID               int64  `json:"skinId,omitempty"`
	SkinOwned            bool   `json:"skinOwned"`
	SkinOwnedKnown       bool   `json:"skinOwnedKnown,omitempty"`
	Owned                bool   `json:"owned"`
	OwnedKnown           bool   `json:"ownedKnown,omitempty"`
	LocalizedDescription string `json:"localizedDescription,omitempty"`
	DisplayCategories    string `json:"displayCategories,omitempty"`
	Type                 string `json:"type,omitempty"`
	Rarity               string `json:"rarity,omitempty"`
	ItemStatus           string `json:"itemStatus,omitempty"`
	RedeemableStatus     string `json:"redeemableStatus,omitempty"`
	Count                int    `json:"count"`
	StoreItemID          int64  `json:"storeItemId,omitempty"`
	DisenchantValue      int    `json:"disenchantValue,omitempty"`
	UpgradeEssenceValue  int    `json:"upgradeEssenceValue,omitempty"`
	Asset                string `json:"asset,omitempty"`
	TilePath             string `json:"tilePath,omitempty"`
	SplashPath           string `json:"splashPath,omitempty"`
	IsSkinRelated        bool   `json:"isSkinRelated"`
	Kind                 string `json:"kind,omitempty"`
	rawKeyEmpty          bool
	rawFieldKeys         []string
	shapeDiagnostics     *lootShapeDiagnostics
}

type lootShapeDiagnostics struct {
	rawEntries        int
	kept              int
	droppedZeroCount  int
	typeCounts        map[string]int
	idPrefixCounts    map[string]int
	knownChestCounts  map[string]int
	unnamedTypeCounts map[string]int
}

var lootChineseNames = map[string]string{
	"CURRENCY_CHAMPION":     "蓝色精粹",
	"CURRENCY_COSMETIC":     "橙色精粹",
	"MATERIAL_KEY":          "战利品宝箱钥匙",
	"MATERIAL_KEY_FRAGMENT": "钥匙碎片",
	// Legacy loot names live in rcp-fe-lol-loot/zh_cn/trans.json, not loot.json.
	"MATERIAL_CLASHTICKETS":  "冠军杯赛挑战券",
	"CHEST_128":              "英雄魔法引擎",
	"CHEST_CHAMPION_MASTERY": "战利品宝箱",
	"CHEST_PROMOTION":        "紫色宝箱",
	"CHEST_GENERIC":          "海克斯科技宝箱",
}

var lootClientIcons = map[string]string{
	"CURRENCY_CHAMPION":      "/fe/lol-loot/assets/loot_item_icons/currency_champion.png",
	"CURRENCY_COSMETIC":      "/fe/lol-loot/assets/loot_item_icons/currency_cosmetic.png",
	"MATERIAL_KEY":           "/fe/lol-loot/assets/loot_item_icons/material_key.png",
	"MATERIAL_KEY_FRAGMENT":  "/fe/lol-loot/assets/loot_item_icons/material_key_fragment.png",
	"MATERIAL_CLASHTICKETS":  "/fe/lol-loot/assets/loot_item_icons/material_clashtickets.png",
	"CHEST_128":              "/fe/lol-loot/assets/loot_item_icons/chest_128.png",
	"CHEST_CHAMPION_MASTERY": "/fe/lol-loot/assets/loot_item_icons/chest_champion_mastery.png",
	"CHEST_PROMOTION":        "/fe/lol-loot/assets/loot_item_icons/chest_promotion.png",
	"CHEST_GENERIC":          "/fe/lol-loot/assets/loot_item_icons/chest_promotion.png",
}

type lootMetadata struct {
	Name        string
	Description string
	Image       string
}

type communityDragonLootCatalog struct {
	LootItems []struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Description string `json:"description"`
		Image       string `json:"image"`
	} `json:"LootItems"`
}

func parseLootCatalog(data []byte) (map[string]lootMetadata, error) {
	var payload communityDragonLootCatalog
	if json.Unmarshal(data, &payload) != nil || len(payload.LootItems) == 0 {
		return nil, errors.New("CommunityDragon loot catalog response changed")
	}
	result := make(map[string]lootMetadata, len(payload.LootItems))
	for _, item := range payload.LootItems {
		token := normalizeLootToken(item.ID)
		if token == "" {
			continue
		}
		result[token] = lootMetadata{
			Name: strings.TrimSpace(item.Name), Description: strings.TrimSpace(item.Description),
			Image: sanitizeClientImagePath(item.Image),
		}
	}
	return result, nil
}

func enrichLootItemsWithMetadata(items []LootItem, skins []Skin, metadata map[string]lootMetadata, observe func(map[string]any)) []LootItem {
	byID := make(map[int64]Skin, len(skins))
	championNames := make(map[int64]string)
	var shape *lootShapeDiagnostics
	if len(items) > 0 {
		shape = items[0].shapeDiagnostics
	}
	for _, skin := range skins {
		byID[skin.ID] = skin
		if skin.ChampionID > 0 && strings.TrimSpace(skin.ChampionName) != "" {
			championNames[skin.ChampionID] = skin.ChampionName
		}
	}
	catalogRevision := ""
	kept := items[:0]
	for index := range items {
		item := &items[index]
		catalogHit, emoteCatalogImage := false, false
		item.Category = lootCategory(*item)
		// Prefer localized inventory names; emotes below use their dedicated catalog.
		if lootNameMissing(*item, item.DisplayName) && !lootNameMissing(*item, item.LocalizedName) {
			item.DisplayName = strings.TrimSpace(item.LocalizedName)
		}
		for _, raw := range []string{item.LootID, item.LootName} {
			entry, ok := metadata[normalizeLootToken(raw)]
			if !ok {
				continue
			}
			catalogHit = true
			if lootNameMissing(*item, item.DisplayName) && !lootNameMissing(*item, entry.Name) {
				item.DisplayName = entry.Name
			}
			if item.LocalizedDescription == "" {
				item.LocalizedDescription = entry.Description
			}
			if item.Asset == "" {
				item.Asset = entry.Image
			}
			if item.Category == "表情" {
				if !lootNameMissing(*item, entry.Name) {
					item.DisplayName = entry.Name
				}
				item.LocalizedDescription = entry.Description
				if entry.Image != "" {
					item.Asset = entry.Image
					item.TilePath, item.SplashPath = "", ""
					emoteCatalogImage = true
				}
			}
			break
		}
		for _, raw := range []string{item.LootID, item.LootName} {
			token := normalizeLootToken(raw)
			if name, ok := lootChineseNames[token]; ok && lootNameMissing(*item, item.DisplayName) {
				item.DisplayName = name
			}
			if icon, ok := lootClientIcons[token]; ok && !emoteCatalogImage {
				item.Asset = icon
			}
		}
		item.Category = lootCategory(*item)
		item.Owned, item.OwnedKnown = false, false
		if item.Category == "英雄" || item.Category == "表情" || item.Category == "守卫" || item.Category == "图标" {
			switch normalizeLootToken(item.ItemStatus) {
			case "OWNED":
				item.OwnedKnown, item.Owned = true, true
			case "NONE":
				item.OwnedKnown = true
			}
		}
		if observe != nil && (item.Category == "宝箱" || (item.Category == "皮肤" && lootSkinID(*item) == 0)) {
			observe(map[string]any{"event": "loot_category_assigned", "category": item.Category,
				"id_prefix": lootIDPrefix(item.LootID), "type": normalizeLootToken(item.Type)})
		}
		if item.Category == "皮肤" {
			item.Kind = lootSkinKind(*item)
			if skinID := lootSkinID(*item); skinID > 0 {
				if skin, ok := byID[skinID]; ok {
					item.SkinID = skinID
					item.DisplayName = skin.Name
					item.SkinOwned = skin.Owned
					item.SkinOwnedKnown = true
					if item.TilePath == "" {
						item.TilePath = skin.TilePath
					}
					if item.SplashPath == "" {
						item.SplashPath = skin.SplashPath
					}
				}
			}
		} else if item.Category == "英雄" {
			item.Kind = "英雄碎片"
			if championID := lootChampionID(*item); championID > 0 {
				if name := strings.TrimSpace(championNames[championID]); name != "" {
					item.DisplayName = name
				}
				if item.Asset == "" {
					item.Asset = fmt.Sprintf("/lol-game-data/assets/v1/champion-icons/%d.png", championID)
				}
			}
		}
		if item.DisplayName == "" {
			item.DisplayName = lootDisplayName(*item)
		}
		if lootNameMissing(*item, item.DisplayName) {
			blank := strings.TrimSpace(item.LootID) == "" && strings.TrimSpace(item.LootName) == ""
			if observe != nil {
				event := map[string]any{
					"event": "loot_name_fallback", "loot_id_prefix": lootIDPrefix(item.LootID),
					"has_localized_name":       strings.TrimSpace(item.LocalizedName) != "",
					"has_loot_name":            strings.TrimSpace(item.LootName) != "",
					"localized_is_placeholder": strings.TrimSpace(item.LocalizedName) == "未命名战利品",
					"raw_key_empty":            item.rawKeyEmpty,
					"type_empty":               strings.TrimSpace(item.Type) == "",
					"display_categories":       normalizeLootToken(item.DisplayCategories),
					"item_status":              normalizeLootToken(item.ItemStatus),
					"catalog_hit":              catalogHit,
				}
				if blank {
					// Identity-less record: log which raw fields the client filled
					// (key names, enum-like status values, artwork path; never the
					// quantity) so the next log can say what the record is.
					event["field_keys"] = item.rawFieldKeys
					event["rarity"] = normalizeLootToken(item.Rarity)
					event["redeemable_status"] = normalizeLootToken(item.RedeemableStatus)
					event["asset"] = lootShellAssetForLog(item.Asset, item.TilePath, item.SplashPath)
					event["store_item_id_set"] = item.StoreItemID > 0
				}
				observe(event)
			}
			if item.shapeDiagnostics != nil {
				// Count entries, not inventory quantity: this preserves the privacy
				// boundary while showing which LCU type still lacks a display name.
				item.shapeDiagnostics.unnamedTypeCounts[normalizeLootToken(item.Type)]++
			}
			if !blank {
				item.DisplayName = lootFallbackDisplayName(*item)
				if item.Category == "表情" {
					item.Asset, item.TilePath, item.SplashPath = "", "", ""
				}
			}
			if blank {
				// The client returned a record with no key, ID, name or type, so
				// there is nothing to look up. Logs from 09-12, 09-13 and 09-24
				// show the same record surviving every retry, so it is a stable
				// blank entry, not a sync race. DataPending only holds while the
				// bounded retries run (see settleBlankLoot); the card keeps the
				// real quantity but never claims a category it cannot know.
				item.Blank = true
				item.DataPending = true
				if catalogRevision == "" {
					catalogRevision = collectionCatalogRevision(skins, metadata)
				}
				item.catalogRevision = catalogRevision
				item.Kind = "类型未知"
				// LCU can build a .png URL from an empty loot name. There is no
				// usable artwork for an identity-less record, so let the card use
				// its existing placeholder instead of requesting that URL.
				item.Asset = ""
				item.TilePath = ""
				item.SplashPath = ""
			}
		}
		kept = append(kept, *item)
	}
	items = kept
	if shape != nil {
		shape.kept = len(items)
	}
	if observe != nil && shape != nil {
		observe(map[string]any{
			"event": "loot_map_shape", "raw_entries": shape.rawEntries, "kept": shape.kept,
			"dropped_zero_count": shape.droppedZeroCount, "type_counts": shape.typeCounts,
			"id_prefix_counts": shape.idPrefixCounts, "known_chest_counts": shape.knownChestCounts, "unnamed_type_counts": shape.unnamedTypeCounts,
		})
	}
	return items
}

// Unknown names are not synchronization failures. Only explicit numeric
// inventory tokens identify a fallback; storeItemId is not assumed equivalent.
func lootFallbackDisplayName(item LootItem) string {
	category := item.Category
	if category == "" {
		category = lootCategory(item)
	}
	for _, raw := range []string{item.LootID, item.LootName} {
		parts := strings.Split(normalizeLootToken(raw), "_")
		for index := len(parts) - 1; index >= 0; index-- {
			if id, err := strconv.ParseInt(parts[index], 10, 64); err == nil && id >= 0 {
				return category + " " + strconv.FormatInt(id, 10)
			}
		}
	}
	return category
}

func lootIDPrefix(value string) string {
	token := normalizeLootToken(value)
	for _, prefix := range []string{"CHEST_", "MATERIAL_", "CURRENCY_", "CHAMPION_", "SKIN_", "STATSTONE_", "EMOTE_", "WARD_", "WARDSKIN_", "SUMMONER_ICON_", "SUMMONERICON_", "COMPANION_", "TFT_"} {
		if strings.HasPrefix(token, prefix) {
			return prefix
		}
	}
	return "OTHER"
}

// lootIdentityEmpty reports a record that carries no key, ID, name or usable
// localized name: nothing a catalog lookup could start from.
func lootIdentityEmpty(item LootItem) bool {
	localized := strings.TrimSpace(item.LocalizedName)
	return strings.TrimSpace(item.LootID) == "" && strings.TrimSpace(item.LootName) == "" && (localized == "" || localized == "未命名战利品")
}

// lootFilledFieldKeys lists the top-level JSON keys of one LCU loot record that
// carry a real value (not null, "", 0, false, [] or {}). Only key names leave
// this function, so the diagnostic shows the shape of an unnamed record without
// copying any of its values.
func lootFilledFieldKeys(raw json.RawMessage) []string {
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil
	}
	keys := make([]string, 0, len(fields))
	for key, value := range fields {
		switch typed := value.(type) {
		case nil:
			continue
		case string:
			if strings.TrimSpace(typed) == "" {
				continue
			}
		case float64:
			if typed == 0 {
				continue
			}
		case bool:
			if !typed {
				continue
			}
		case []any:
			if len(typed) == 0 {
				continue
			}
		case map[string]any:
			if len(typed) == 0 {
				continue
			}
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// lootShellAssetForLog returns the first artwork path an unnamed record carries.
// Catalog artwork names identify an item type, not a player's inventory.
func lootShellAssetForLog(paths ...string) string {
	for _, path := range paths {
		if path = strings.TrimSpace(path); path != "" {
			if len(path) > 160 {
				path = path[:160]
			}
			return path
		}
	}
	return ""
}

func lootNameMissing(item LootItem, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || name == "未命名战利品" {
		return true
	}
	if id := strings.TrimSpace(item.LootID); id != "" && normalizeLootToken(name) == normalizeLootToken(id) {
		return true
	}
	return lootIDPrefix(item.LootName) != "OTHER" && normalizeLootToken(name) == normalizeLootToken(item.LootName)
}

func lootKnownChestKind(value string) string {
	switch normalizeLootToken(value) {
	case "CHEST_CHAMPION_MASTERY":
		return "mastery"
	case "CHEST_PROMOTION":
		return "promotion"
	case "CHEST_GENERIC":
		return "generic"
	case "CHEST_224":
		return "masterwork"
	case "CHEST_688":
		return "premium-mastery"
	default:
		return "other"
	}
}

func lootSkinKind(item LootItem) string {
	combined := strings.Join([]string{normalizeLootToken(item.Type), normalizeLootToken(item.DisplayCategories), normalizeLootToken(item.LootID), normalizeLootToken(item.LootName)}, "_")
	if strings.Contains(combined, "RENTAL") || strings.Contains(combined, "SHARD") {
		return "皮肤碎片"
	}
	return "完整皮肤"
}

func lootIsChest(item LootItem) bool {
	if normalizeLootToken(item.Type) == "CHEST" {
		return true
	}
	for _, value := range []string{item.LootID, item.LootName} {
		if strings.HasPrefix(normalizeLootToken(value), "CHEST_") {
			return true
		}
	}
	return false
}

func lootCategory(item LootItem) string {
	combined := strings.Join([]string{normalizeLootToken(item.Type), normalizeLootToken(item.DisplayCategories), normalizeLootToken(item.LootID), normalizeLootToken(item.LootName)}, "_")
	switch {
	// Classify the container itself, not the skin/emote it might contain.
	case lootIsChest(item):
		return "宝箱"
	case item.IsSkinRelated:
		return "皮肤"
	case lootChampionID(item) > 0:
		return "英雄"
	case strings.Contains(combined, "LITTLE_LEGEND"), strings.Contains(combined, "COMPANION"), strings.Contains(combined, "TFT_COMPANION"):
		return "小小英雄"
	case strings.Contains(combined, "STATSTONE"), strings.Contains(combined, "ETERNAL"):
		return "永恒星碑"
	case strings.Contains(combined, "EMOTE"):
		return "表情"
	case strings.Contains(combined, "WARD"):
		return "守卫"
	case strings.Contains(combined, "PROFILE_ICON"), strings.Contains(combined, "SUMMONER_ICON"), strings.Contains(combined, "ICON"):
		return "图标"
	default:
		return "材料"
	}
}

func normalizeLootToken(value string) string {
	value = strings.ToUpper(strings.TrimSpace(value))
	value = strings.NewReplacer("-", "_", " ", "_").Replace(value)
	return value
}

func lootSkinID(item LootItem) int64 {
	for _, raw := range []string{item.LootID, item.LootName} {
		token := normalizeLootToken(raw)
		if !strings.Contains(token, "SKIN") {
			continue
		}
		parts := strings.Split(token, "_")
		for index := len(parts) - 1; index >= 0; index-- {
			id, err := strconv.ParseInt(parts[index], 10, 64)
			if err == nil && id > 0 {
				return id
			}
		}
	}
	return 0
}

func lootChampionID(item LootItem) int64 {
	for _, raw := range []string{item.LootID, item.LootName} {
		token := normalizeLootToken(raw)
		if !strings.HasPrefix(token, "CHAMPION_") || strings.HasPrefix(token, "CHAMPION_SKIN_") {
			continue
		}
		parts := strings.Split(token, "_")
		for index := len(parts) - 1; index >= 1; index-- {
			id, err := strconv.ParseInt(parts[index], 10, 64)
			if err == nil && id > 0 {
				return id
			}
		}
	}
	return 0
}

type RewardItem struct {
	ID       string `json:"id,omitempty"`
	ItemID   string `json:"itemId,omitempty"`
	ItemType string `json:"itemType,omitempty"`
	Title    string `json:"title,omitempty"`
	Details  string `json:"details,omitempty"`
	Quantity int    `json:"quantity"`
	IconURL  string `json:"iconUrl,omitempty"`
}

type RewardGrant struct {
	ValidationError string       `json:"-"`
	ID              string       `json:"id"`
	RewardGroupID   string       `json:"rewardGroupId,omitempty"`
	DisplayGroup    string       `json:"displayGroup,omitempty"`
	Status          string       `json:"status"`
	DateCreated     string       `json:"dateCreated,omitempty"`
	Title           string       `json:"title,omitempty"`
	Description     string       `json:"description,omitempty"`
	MinSelections   int          `json:"minSelections,omitempty"`
	MaxSelections   int          `json:"maxSelections,omitempty"`
	Items           []RewardItem `json:"items"`
}

type AccountData struct {
	Profile            SummonerProfile      `json:"profile"`
	Loot               []LootItem           `json:"loot"`
	Rewards            []RewardGrant        `json:"rewards"`
	SanctumSparks      int                  `json:"sanctumSparks"`
	SanctumSparksKnown bool                 `json:"sanctumSparksKnown"`
	Capabilities       []EndpointCapability `json:"capabilities"`
}

type ChampionMastery struct {
	ChampionID                   int64                   `json:"championId"`
	ChampionLevel                int64                   `json:"championLevel"`
	ChampionPoints               int64                   `json:"championPoints"`
	LastPlayTime                 int64                   `json:"lastPlayTime"`
	ChampionPointsSinceLastLevel *int64                  `json:"championPointsSinceLastLevel,omitempty"`
	ChampionPointsUntilNextLevel *int64                  `json:"championPointsUntilNextLevel,omitempty"`
	MarkRequiredForNextLevel     *int64                  `json:"markRequiredForNextLevel,omitempty"`
	TokensEarned                 *int64                  `json:"tokensEarned,omitempty"`
	ChampionSeasonMilestone      *int64                  `json:"championSeasonMilestone,omitempty"`
	MilestoneGrades              []string                `json:"milestoneGrades,omitempty"`
	NextSeasonMilestone          *masterySeasonMilestone `json:"nextSeasonMilestone,omitempty"`
}

type masterySeasonMilestone struct {
	RequireGradeCounts map[string]int `json:"requireGradeCounts"`
	RewardMarks        int            `json:"rewardMarks"`
	Bonus              bool           `json:"bonus"`
	TotalGamesRequires int            `json:"totalGamesRequires"`
}

type SkinDetailData struct {
	PriceRP              int  `json:"priceRp,omitempty"`
	PriceKnown           bool `json:"priceKnown"`
	HasBorder            bool `json:"hasBorder"`
	BorderOwnershipKnown bool `json:"borderOwnershipKnown"`
	OwnsBorder           bool `json:"ownsBorder"`
}

type SummonerAPI struct {
	client *LCUClient
	ctx    context.Context
}
type SkinCatalogAPI struct{ client *LCUClient }
type InventoryAPI struct {
	client *LCUClient
	reads  *collectionReads
}

func (api InventoryAPI) get(path string) ([]byte, error) {
	if api.reads != nil {
		return api.reads.get(path)
	}
	return api.client.GetBytes(path)
}

type LootAPI struct {
	client  *LCUClient
	observe func(map[string]any)
}
type RewardsAPI struct{ client *LCUClient }
type ChampionMasteryAPI struct{ client *LCUClient }
type StoreAPI struct{ client *LCUClient }
type SkinAppearanceAPI struct{ client *LCUClient }

func NewSummonerAPI(client *LCUClient) SummonerAPI       { return SummonerAPI{client: client} }
func NewSkinCatalogAPI(client *LCUClient) SkinCatalogAPI { return SkinCatalogAPI{client: client} }
func NewLootAPI(client *LCUClient) LootAPI               { return LootAPI{client: client} }
func NewObservedLootAPI(client *LCUClient, observe func(map[string]any)) LootAPI {
	return LootAPI{client: client, observe: observe}
}
func NewRewardsAPI(client *LCUClient) RewardsAPI { return RewardsAPI{client: client} }
func NewChampionMasteryAPI(client *LCUClient) ChampionMasteryAPI {
	return ChampionMasteryAPI{client: client}
}
func NewStoreAPI(client *LCUClient) StoreAPI { return StoreAPI{client: client} }
func NewSkinAppearanceAPI(client *LCUClient) SkinAppearanceAPI {
	return SkinAppearanceAPI{client: client}
}

func (api SummonerAPI) withContext(ctx context.Context) SummonerAPI {
	api.ctx = ctx
	return api
}

func (api SummonerAPI) Current() (Summoner, error) {
	ctx := api.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	var object map[string]any
	if err := api.client.GetJSONContext(ctx, "/lol-summoner/v1/current-summoner", &object); err != nil {
		return Summoner{}, fmt.Errorf("current summoner: %w", err)
	}
	summoner := summonerFromLCUObject(object)
	if summoner.SummonerID == 0 {
		return Summoner{}, errors.New("current summoner is not ready")
	}
	return summoner, nil
}

func summonerFromLCUObject(object map[string]any) Summoner {
	return Summoner{
		SummonerID: firstInt(object, "summonerId"), AccountID: firstInt(object, "accountId"),
		PUUID: firstString(object, "puuid"), DisplayName: firstString(object, "displayName"),
		GameName: firstString(object, "gameName"), TagLine: firstString(object, "tagLine"),
		ProfileIconID: firstInt(object, "profileIconId"), SummonerLevel: firstInt(object, "summonerLevel"),
	}
}

func (api SummonerAPI) Profile() (SummonerProfile, EndpointCapability) {
	const path = "/lol-summoner/v1/current-summoner/summoner-profile"
	var profile SummonerProfile
	capability := EndpointCapability{Name: "summoner-profile", Path: path}
	ctx := api.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if err := api.client.GetJSONContext(ctx, path, &profile); err != nil {
		return SummonerProfile{}, optionalCapabilityError(capability, err)
	}
	capability.State = capabilityAvailable
	capability.Count = 1
	return profile, capability
}

func (api SkinCatalogAPI) Load() ([]Skin, error) {
	return loadSkinCatalog(api.client)
}

func (api InventoryAPI) OwnedSkinIDs(summonerID int64, catalog []Skin) (map[int64]bool, []OwnershipSourceStatus, error) {
	return loadOwnedSkinInventory(api.client, summonerID, catalog, api.reads)
}

func (api InventoryAPI) OwnedChampionIDs(summonerID int64) (map[int64]bool, EndpointCapability) {
	paths := []string{
		fmt.Sprintf("/lol-champions/v1/inventories/%d/champions-minimal", summonerID),
		fmt.Sprintf("/lol-champions/v1/inventories/%d/champions", summonerID),
	}
	capability := EndpointCapability{Name: "owned-champions", Path: paths[0]}
	for _, path := range paths {
		data, err := api.get(path)
		if err != nil {
			capability = optionalCapabilityError(EndpointCapability{Name: capability.Name, Path: path}, err)
			continue
		}
		var root any
		if err := json.Unmarshal(data, &root); err != nil {
			capability.State = capabilityFailed
			capability.Detail = "客户端返回了无效的英雄库存数据"
			return map[int64]bool{}, capability
		}
		ids := extractOwnedChampionIDs(root)
		capability.Path = path
		capability.State = capabilityAvailable
		capability.Count = len(ids)
		return ids, capability
	}
	return map[int64]bool{}, capability
}

func (api InventoryAPI) SkinAcquisitionDates(summonerID int64, ownedIDs map[int64]bool) (map[int64]string, EndpointCapability) {
	skinDates, capability, _ := api.skinAndChromaAcquisitionDates(summonerID, ownedIDs, nil, false)
	return skinDates, capability
}

// skinAndChromaAcquisitionDates 在同一次流式遍历中分表提取皮肤与炫彩的获取日期及冲突，
// 避免并发双倍反序列化大体积库存 JSON，同时确保 skin-acquisition-time 能力计数与 Detail 仅反映皮肤状态。
func (api InventoryAPI) skinAndChromaAcquisitionDates(summonerID int64, ownedSkinIDs, ownedChromaIDs map[int64]bool, includeChromas bool) (map[int64]string, EndpointCapability, map[int64]string) {
	paths := []string{
		fmt.Sprintf("/lol-champions/v1/inventories/%d/skins-minimal", summonerID),
		fmt.Sprintf("/lol-champions/v1/inventories/%d/champions", summonerID),
		"/lol-inventory/v2/inventory/CHAMPION_SKIN",
	}
	capability := EndpointCapability{Name: "skin-acquisition-time", Path: "3 个本机库存端点"}
	skinMerged := map[int64]string{}
	skinConflicts := map[int64]bool{}
	trackChromas := includeChromas && len(ownedChromaIDs) > 0
	var chromaMerged map[int64]string
	var chromaConflicts map[int64]bool
	if trackChromas {
		chromaMerged = map[int64]string{}
		chromaConflicts = map[int64]bool{}
	}
	mergeSourceDates := func(source map[int64]string, merged map[int64]string, conflicts map[int64]bool) {
		for id, value := range source {
			if existing, ok := merged[id]; ok && existing != value {
				conflicts[id] = true
				delete(merged, id)
				continue
			}
			if !conflicts[id] {
				merged[id] = value
			}
		}
	}
	supported := 0
	invalid := 0
	now := time.Now()
	for _, path := range paths {
		var data []byte
		var err error
		if api.reads != nil {
			data, err = api.reads.captured(path)
		} else {
			data, err = api.get(path)
		}
		if err != nil {
			continue
		}
		skinSourceDates := map[int64]string{}
		skinSourceConflicts := map[int64]bool{}
		var chromaSourceDates map[int64]string
		var chromaSourceConflicts map[int64]bool
		if trackChromas {
			chromaSourceDates = map[int64]string{}
			chromaSourceConflicts = map[int64]bool{}
		}
		if err := streamJSONArrayOrRoot(data, func(elem any) {
			extractSkinAcquisitionDatesInto(elem, now, ownedSkinIDs, skinSourceDates, skinSourceConflicts)
			if trackChromas {
				extractSkinAcquisitionDatesInto(elem, now, ownedChromaIDs, chromaSourceDates, chromaSourceConflicts)
			}
		}); err != nil {
			invalid++
			continue
		}
		supported++
		mergeSourceDates(skinSourceDates, skinMerged, skinConflicts)
		if trackChromas {
			mergeSourceDates(chromaSourceDates, chromaMerged, chromaConflicts)
		}
	}
	capability.Count = len(skinMerged)
	if supported == 0 {
		capability.State = capabilityUnsupported
		capability.Detail = "当前国服客户端未提供可读取的皮肤获取时间端点"
		return skinMerged, capability, chromaMerged
	}
	capability.State = capabilityAvailable
	capability.Detail = fmt.Sprintf("已读取 %d/3 个本机端点", supported)
	if len(skinMerged) == 0 {
		capability.Detail += "，但没有返回可核验的获取日期；不会伪造时间顺序"
	}
	if invalid > 0 {
		capability.Detail += fmt.Sprintf("；%d 个端点数据格式无效", invalid)
	}
	if len(skinConflicts) > 0 {
		capability.Detail += fmt.Sprintf("；已排除 %d 个时间冲突项", len(skinConflicts))
	}
	return skinMerged, capability, chromaMerged
}

func (api ChampionMasteryAPI) All(puuid string) (map[int64]ChampionMastery, EndpointCapability) {
	return api.AllContext(context.Background(), puuid)
}

func (api ChampionMasteryAPI) AllContext(ctx context.Context, puuid string) (map[int64]ChampionMastery, EndpointCapability) {
	path := "/lol-champion-mastery/v1/" + url.PathEscape(strings.TrimSpace(puuid)) + "/champion-mastery"
	capability := EndpointCapability{Name: "champion-mastery", Path: path}
	if strings.TrimSpace(puuid) == "" {
		capability.State = capabilityUnsupported
		capability.Detail = "当前客户端未提供玩家 PUUID"
		return map[int64]ChampionMastery{}, capability
	}
	data, err := api.client.GetBytesContext(ctx, path)
	if err != nil {
		return map[int64]ChampionMastery{}, optionalCapabilityError(capability, err)
	}
	masteries, err := decodeChampionMasteries(data)
	if err != nil {
		capability.State = capabilityFailed
		capability.Detail = "客户端返回了无效的英雄熟练度数据"
		return map[int64]ChampionMastery{}, capability
	}
	result := make(map[int64]ChampionMastery, len(masteries))
	for _, mastery := range masteries {
		if mastery.ChampionID > 0 {
			result[mastery.ChampionID] = mastery
		}
	}
	capability.State = capabilityAvailable
	capability.Count = len(result)
	return result, capability
}

func (api StoreAPI) SkinPriceContext(ctx context.Context, skinID int64) (int, bool) {
	if skinID <= 0 {
		return 0, false
	}
	data, err := api.client.GetBytesContext(ctx, fmt.Sprintf("/lol-store/v1/skins/%d", skinID))
	if err != nil {
		return 0, false
	}
	var root any
	if json.Unmarshal(data, &root) != nil {
		return 0, false
	}
	return extractRPPrice(root)
}

func (api SkinAppearanceAPI) BorderStatusContext(ctx context.Context, skin Skin) (hasBorder, ownershipKnown, owned bool) {
	data, err := api.client.GetBytesContext(ctx, fmt.Sprintf("/lol-game-data/assets/v1/champions/%d.json", skin.ChampionID))
	if err != nil {
		return false, false, false
	}
	var root any
	if json.Unmarshal(data, &root) != nil {
		return false, false, false
	}
	hasBorder, contentIDs := skinBorderContentIDs(root, skin.ID)
	if !hasBorder || len(contentIDs) == 0 {
		return hasBorder, false, false
	}
	sawSupportedInventory := false
	for _, path := range []string{"/lol-inventory/v2/inventory/SKIN_BORDER", "/lol-inventory/v1/inventory?inventoryTypes=SKIN_BORDER", "/lol-regalia/v3/inventory/SKIN_BORDER"} {
		inventory, requestErr := api.client.GetBytesContext(ctx, path)
		if requestErr != nil {
			continue
		}
		var inventoryRoot any
		if json.Unmarshal(inventory, &inventoryRoot) != nil {
			continue
		}
		sawSupportedInventory = true
		ownedIDs := extractInventoryContentIDs(inventoryRoot)
		for contentID := range contentIDs {
			if ownedIDs[contentID] {
				return true, true, true
			}
		}
	}
	return true, sawSupportedInventory, false
}

func (api LootAPI) PlayerLoot() ([]LootItem, EndpointCapability) {
	const path = "/lol-loot/v1/player-loot-map"
	var rawMap map[string]json.RawMessage
	capability := EndpointCapability{Name: "player-loot", Path: path}
	data, err := api.client.GetBytes(path)
	if err == nil {
		if decodeErr := json.Unmarshal(data, &rawMap); decodeErr != nil {
			err = fmt.Errorf("decode %s: %w", path, decodeErr)
		}
	}
	if err != nil {
		return nil, optionalCapabilityError(capability, err)
	}
	lootMap := make(map[string]LootItem, len(rawMap))
	rawFieldKeys := make(map[string][]string)
	for key, raw := range rawMap {
		var item LootItem
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, optionalCapabilityError(capability, fmt.Errorf("decode %s: %w", path, err))
		}
		lootMap[key] = item
		if strings.TrimSpace(key) == "" && strings.TrimSpace(item.LootID) == "" && strings.TrimSpace(item.LootName) == "" {
			rawFieldKeys[key] = lootFilledFieldKeys(raw)
		}
	}
	items := make([]LootItem, 0, len(lootMap))
	droppedZeroCount := 0
	typeCounts := make(map[string]int)
	idPrefixCounts := make(map[string]int)
	knownChestCounts := make(map[string]int)
	shape := &lootShapeDiagnostics{
		rawEntries: len(lootMap), typeCounts: typeCounts, idPrefixCounts: idPrefixCounts, knownChestCounts: knownChestCounts,
		unnamedTypeCounts: make(map[string]int),
	}
	for key, item := range lootMap {
		item.rawKeyEmpty = strings.TrimSpace(key) == ""
		item.rawFieldKeys = rawFieldKeys[key]
		if item.LootID == "" {
			item.LootID = key
		}
		item.Asset = sanitizeClientImagePath(item.Asset)
		item.TilePath = sanitizeClientImagePath(item.TilePath)
		item.SplashPath = sanitizeClientImagePath(item.SplashPath)
		item.IsSkinRelated = isSkinLoot(item)
		if item.Count > 0 {
			items = append(items, item)
			typeCounts[normalizeLootToken(item.Type)]++
			idPrefixCounts[lootIDPrefix(item.LootID)]++
			if lootIDPrefix(item.LootID) == "CHEST_" {
				knownChestCounts[lootKnownChestKind(item.LootID)]++
			}
		} else {
			droppedZeroCount++
		}
	}
	shape.kept = len(items)
	shape.droppedZeroCount = droppedZeroCount
	for index := range items {
		items[index].shapeDiagnostics = shape
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].IsSkinRelated != items[j].IsSkinRelated {
			return items[i].IsSkinRelated
		}
		// A record with no identity has no name to sort by; keep it after every
		// real item instead of letting the empty string float to the front.
		if leftBlank, rightBlank := lootIdentityEmpty(items[i]), lootIdentityEmpty(items[j]); leftBlank != rightBlank {
			return rightBlank
		}
		left, right := lootDisplayName(items[i]), lootDisplayName(items[j])
		if left != right {
			return left < right
		}
		return items[i].LootID < items[j].LootID
	})
	capability.State = capabilityAvailable
	capability.Count = len(items)
	if len(lootMap) == 0 {
		capability.State = "pending"
		capability.Detail = "客户端数据暂未同步，可稍后重试"
	}
	if api.observe != nil && len(items) == 0 {
		api.observe(map[string]any{
			"event": "loot_map_shape", "raw_entries": len(lootMap), "kept": len(items),
			"dropped_zero_count": droppedZeroCount, "type_counts": typeCounts, "id_prefix_counts": idPrefixCounts,
			"known_chest_counts": knownChestCounts, "unnamed_type_counts": map[string]int{},
		})
	}
	return items, capability
}

func (api LootAPI) SanctumSparks() (int, EndpointCapability) {
	const path = "/lol-inventory/v1/wallet/lol_blessing_token"
	capability := EndpointCapability{Name: "sanctum-sparks", Path: path}
	var payload any
	if err := api.client.GetJSON(path, &payload); err != nil {
		return 0, optionalCapabilityError(capability, err)
	}
	balance, ok := walletBalance(payload)
	if !ok || balance < 0 {
		capability.State = capabilityFailed
		capability.Detail = "客户端返回了无法识别的圣堂花火余额格式"
		return 0, capability
	}
	capability.State = capabilityAvailable
	capability.Count = balance
	return balance, capability
}

func walletBalance(value any) (int, bool) {
	switch typed := value.(type) {
	case float64:
		if typed >= 0 && typed == float64(int(typed)) {
			return int(typed), true
		}
	case json.Number:
		parsed, err := strconv.Atoi(typed.String())
		return parsed, err == nil && parsed >= 0
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(typed))
		return parsed, err == nil && parsed >= 0
	case map[string]any:
		for _, key := range []string{"lol_blessing_token", "balance", "amount", "quantity", "count", "value"} {
			if candidate, exists := typed[key]; exists {
				if balance, ok := walletBalance(candidate); ok {
					return balance, true
				}
			}
		}
	}
	return 0, false
}

func sanitizeClientImagePath(value string) string {
	value = strings.TrimSpace(value)
	lower := strings.ToLower(value)
	for _, prefix := range []string{"/lol-game-data/assets/", "/fe/lol-loot/assets/loot_item_icons/", "/fe/lol-static-assets/images/currency/icons/"} {
		if strings.HasPrefix(lower, prefix) && !strings.Contains(value, "..") {
			return value
		}
	}
	return ""
}

func (api RewardsAPI) PendingGrants() ([]RewardGrant, EndpointCapability) {
	return api.PendingGrantsContext(context.Background())
}

func (api RewardsAPI) PendingGrantsContext(ctx context.Context) ([]RewardGrant, EndpointCapability) {
	const path = "/lol-rewards/v1/grants"
	var raw []struct {
		Info struct {
			ID            string `json:"id"`
			Status        string `json:"status"`
			DateCreated   string `json:"dateCreated"`
			GrantElements []struct {
				ElementID string `json:"elementId"`
				ItemID    string `json:"itemId"`
				ItemType  string `json:"itemType"`
				Quantity  int    `json:"quantity"`
			} `json:"grantElements"`
		} `json:"info"`
		RewardGroup struct {
			ID                      string `json:"id"`
			SelectionStrategyConfig struct {
				MinSelectionsAllowed int `json:"minSelectionsAllowed"`
				MaxSelectionsAllowed int `json:"maxSelectionsAllowed"`
			} `json:"selectionStrategyConfig"`
			Localizations struct {
				Title       string `json:"title"`
				Description string `json:"description"`
			} `json:"localizations"`
			Rewards []struct {
				ID            string `json:"id"`
				ItemID        string `json:"itemId"`
				ItemType      string `json:"itemType"`
				Quantity      int    `json:"quantity"`
				Localizations struct {
					Title   string `json:"title"`
					Details string `json:"details"`
				} `json:"localizations"`
				Media struct {
					IconURL string `json:"iconUrl"`
				} `json:"media"`
			} `json:"rewards"`
		} `json:"rewardGroup"`
	}
	capability := EndpointCapability{Name: "pending-rewards", Path: path}
	if err := api.client.RequestJSON(ctx, http.MethodGet, path, nil, &raw); err != nil {
		return nil, optionalCapabilityError(capability, err)
	}
	grants := make([]RewardGrant, 0, len(raw))
	for _, source := range raw {
		if !isPendingRewardStatus(source.Info.Status) {
			continue
		}
		grant := RewardGrant{
			ID: source.Info.ID, RewardGroupID: source.RewardGroup.ID, Status: source.Info.Status,
			DateCreated: source.Info.DateCreated, Title: rewardTitle(source.RewardGroup.Localizations.Title), Description: rewardDescription(source.RewardGroup.Localizations.Description),
			MinSelections: source.RewardGroup.SelectionStrategyConfig.MinSelectionsAllowed,
			MaxSelections: source.RewardGroup.SelectionStrategyConfig.MaxSelectionsAllowed,
		}
		for _, item := range source.RewardGroup.Rewards {
			quantity := item.Quantity
			// Display rewards may omit quantity while the matching grant element
			// supplies it. Require exact option and item identity; never borrow a
			// quantity from another currency reward or sum duplicate elements.
			for _, element := range source.Info.GrantElements {
				if item.ID == "" || element.ElementID != item.ID || item.ItemID == "" || element.ItemID != item.ItemID || item.ItemType == "" || !strings.EqualFold(element.ItemType, item.ItemType) || element.Quantity <= 0 {
					continue
				}
				if quantity > 0 && quantity != element.Quantity {
					grant.ValidationError = "同一奖励返回了不同数量，请在客户端确认"
					continue
				}
				quantity = element.Quantity
			}
			grant.Items = append(grant.Items, RewardItem{ID: item.ID, ItemID: item.ItemID, ItemType: item.ItemType, Title: item.Localizations.Title, Details: item.Localizations.Details, Quantity: quantity, IconURL: sanitizeAssetPath(item.Media.IconURL)})
		}
		if len(grant.Items) == 0 {
			for _, item := range source.Info.GrantElements {
				grant.Items = append(grant.Items, RewardItem{ID: item.ElementID, ItemID: item.ItemID, ItemType: item.ItemType, Title: item.ItemID, Quantity: item.Quantity})
			}
		}
		// Missing localization is not evidence of a battle pass. Keep each grant's
		// identity; equal currency rewards can belong to different entitlements.
		grants = append(grants, grant)
	}
	capability.State = capabilityAvailable
	grants = uniqueRewardGrants(grants)
	capability.Count = len(grants)
	return grants, capability
}

// Only a grant ID identifies an entitlement. Equal items or localization do not.
func uniqueRewardGrants(grants []RewardGrant) []RewardGrant {
	result := make([]RewardGrant, 0, len(grants))
	seen := make(map[string]int, len(grants))
	for _, grant := range grants {
		if index, ok := seen[grant.ID]; ok && grant.ID != "" {
			previous := result[index]
			previous.ValidationError = ""
			if !reflect.DeepEqual(previous, grant) {
				result[index].ValidationError = "同一奖励标识返回了不同明细，请在客户端确认"
			}
			continue
		}
		seen[grant.ID] = len(result)
		result = append(result, grant)
	}
	return result
}

func rewardTitle(value string) string {
	value = strings.TrimSpace(value)
	if rewardLocalizationPlaceholder(value) {
		return "待领取奖励"
	}
	return value
}

func rewardDescription(value string) string {
	value = strings.TrimSpace(value)
	if rewardLocalizationPlaceholder(value) {
		return ""
	}
	return value
}

func rewardLocalizationPlaceholder(value string) bool {
	upper := strings.ToUpper(value)
	if value == "" || strings.Contains(upper, "DO NOT TRANSLATE") {
		return true
	}
	hasLetter, placeholderShape := false, true
	for _, character := range value {
		switch {
		case character >= 'A' && character <= 'Z':
			hasLetter = true
		case character == '_' || character == ' ':
		default:
			placeholderShape = false
		}
	}
	return hasLetter && placeholderShape
}

func optionalCapabilityError(capability EndpointCapability, err error) EndpointCapability {
	if isCancellation(err) {
		capability.State = capabilityCanceled
		return capability
	}
	var httpErr *LCUHTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == 404 {
		capability.State = capabilityUnsupported
		capability.Detail = "当前客户端版本未提供此只读接口"
		return capability
	}
	capability.State = capabilityFailed
	capability.Detail = "读取失败；不影响皮肤剩余计算"
	return capability
}

func isSkinLoot(item LootItem) bool {
	normalize := func(value string) string {
		return strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(value), "-", "_"), " ", "_"))
	}
	typeName := normalize(item.Type)
	categories := normalize(item.DisplayCategories)
	lootID := normalize(item.LootID)
	for _, value := range []string{typeName, categories} {
		if value == "SKIN" || value == "CHAMPION_SKIN" || value == "SKIN_SHARD" || strings.HasPrefix(value, "CHAMPION_SKIN_") {
			return true
		}
	}
	return strings.HasPrefix(lootID, "CHAMPION_SKIN_") || strings.HasPrefix(lootID, "SKIN_SHARD_")
}

func lootDisplayName(item LootItem) string {
	if strings.TrimSpace(item.LocalizedName) != "" {
		return strings.TrimSpace(item.LocalizedName)
	}
	if strings.TrimSpace(item.LootName) != "" {
		return strings.TrimSpace(item.LootName)
	}
	return item.LootID
}

func isPendingRewardStatus(status string) bool {
	normalized := strings.ToUpper(strings.TrimSpace(status))
	return normalized != "" && normalized != "CLAIMED" && normalized != "FULFILLED" && normalized != "COMPLETED" && normalized != "EXPIRED" && normalized != "REVOKED"
}

func decodeChampionMasteries(data []byte) ([]ChampionMastery, error) {
	var direct []ChampionMastery
	if err := json.Unmarshal(data, &direct); err == nil {
		return direct, nil
	}
	var wrapper struct {
		Masteries []ChampionMastery `json:"masteries"`
	}
	if err := json.Unmarshal(data, &wrapper); err != nil {
		return nil, err
	}
	return wrapper.Masteries, nil
}

func extractOwnedChampionIDs(value any) map[int64]bool {
	result := map[int64]bool{}
	var walk func(any)
	walk = func(current any) {
		switch typed := current.(type) {
		case []any:
			for _, child := range typed {
				walk(child)
			}
		case map[string]any:
			_, isSkin := typed["championId"]
			id := firstInt(typed, "id")
			owned, evidence, conflict := ownershipDecision(typed)
			if !isSkin && id > 0 && id < 60000 && owned && evidence && !conflict {
				result[id] = true
			}
			for key, child := range typed {
				switch strings.ToLower(key) {
				case "champions", "items", "inventory", "data":
					walk(child)
				}
			}
		}
	}
	walk(value)
	return result
}

func extractSkinAcquisitionDatesForOwned(value any, now time.Time, ownedIDs map[int64]bool) map[int64]string {
	result := map[int64]string{}
	conflicts := map[int64]bool{}
	extractSkinAcquisitionDatesInto(value, now, ownedIDs, result, conflicts)
	return result
}

func extractSkinAcquisitionDatesInto(value any, now time.Time, ownedIDs map[int64]bool, result map[int64]string, conflicts map[int64]bool) {
	latestAllowed := now.Add(24 * time.Hour).UnixMilli()
	const earliestAllowed int64 = 1230768000000 // 2009-01-01 UTC
	var walk func(any)
	walk = func(current any) {
		switch typed := current.(type) {
		case []any:
			for _, child := range typed {
				walk(child)
			}
		case map[string]any:
			owned, evidence, conflict := ownershipDecision(typed)
			id, _ := inventorySkinIdentity(typed)
			if id == 0 {
				id = firstInt(typed, "id")
			}
			verifiedOwned := owned && evidence && !conflict
			if len(ownedIDs) > 0 {
				verifiedOwned = ownedIDs[id]
			}
			if verifiedOwned {
				purchaseDate := skinPurchaseDateMillis(typed)
				if id > 0 && purchaseDate >= earliestAllowed && purchaseDate <= latestAllowed {
					formatted := time.UnixMilli(purchaseDate).UTC().Format(time.RFC3339)
					if existing, ok := result[id]; ok && existing != formatted {
						conflicts[id] = true
						delete(result, id)
					} else if !conflicts[id] {
						result[id] = formatted
					}
				}
			}
			for _, child := range typed {
				walk(child)
			}
		}
	}
	walk(value)
}

func skinPurchaseDateMillis(object map[string]any) int64 {
	if value := firstPurchaseDateMillis(object); value > 0 {
		return value
	}
	ownership, ok := object["ownership"].(map[string]any)
	if !ok {
		return 0
	}
	if value := firstPurchaseDateMillis(ownership); value > 0 {
		return value
	}
	if rental, ok := ownership["rental"].(map[string]any); ok {
		return firstPurchaseDateMillis(rental)
	}
	return 0
}

func firstPurchaseDateMillis(object map[string]any) int64 {
	accepted := map[string]bool{
		"purchased": true, "purchasedate": true, "purchasedatemillis": true, "acquisitiondate": true,
		"acquireddate": true, "dateacquired": true, "ownedsince": true,
	}
	for key, value := range object {
		normalized := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(key, "_", ""), "-", ""))
		if !accepted[normalized] {
			continue
		}
		if parsed, ok := purchaseDateMillis(value); ok {
			return parsed
		}
	}
	return 0
}

func purchaseDateMillis(value any) (int64, bool) {
	var number int64
	switch typed := value.(type) {
	case float64:
		if typed != float64(int64(typed)) {
			return 0, false
		}
		number = int64(typed)
	case json.Number:
		parsed, err := typed.Int64()
		if err != nil {
			return 0, false
		}
		number = parsed
	case int64:
		number = typed
	case int:
		number = int64(typed)
	case string:
		text := strings.TrimSpace(typed)
		if parsed, err := strconv.ParseInt(text, 10, 64); err == nil {
			number = parsed
		} else if parsedTime, err := time.Parse(time.RFC3339Nano, text); err == nil {
			return parsedTime.UnixMilli(), true
		} else {
			return 0, false
		}
	default:
		return 0, false
	}
	if number > 0 && number < 100000000000 {
		number *= 1000
	} else if number >= 100000000000000000 {
		number /= 1000000
	} else if number >= 100000000000000 {
		number /= 1000
	}
	return number, number > 0
}

func extractRPPrice(value any) (int, bool) {
	type candidate struct {
		priority int
		value    int
	}
	var candidates []candidate
	add := func(priority int, raw any) {
		number, ok := numericValue(raw)
		price := int(number)
		if ok && number == float64(price) && price > 0 && price < 100000 {
			candidates = append(candidates, candidate{priority: priority, value: price})
		}
	}
	var walk func(any)
	walk = func(current any) {
		switch typed := current.(type) {
		case []any:
			for _, child := range typed {
				walk(child)
			}
		case map[string]any:
			for key, raw := range typed {
				normalized := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(key, "_", ""), "-", ""))
				switch normalized {
				case "rp", "rpcost", "priceinrp", "rpprice":
					add(0, raw)
				}
			}
			currency := strings.ToUpper(firstString(typed, "currency", "currencyType", "type"))
			if currency == "RP" || currency == "RIOT_POINTS" || currency == "RIOTPOINTS" {
				for _, key := range []string{"basePrice", "price", "cost", "amount"} {
					if raw, ok := typed[key]; ok {
						add(1, raw)
						break
					}
				}
			}
			for _, child := range typed {
				walk(child)
			}
		}
	}
	walk(value)
	if len(candidates) == 0 {
		return 0, false
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].priority < candidates[j].priority })
	bestPriority := candidates[0].priority
	bestValue := candidates[0].value
	for _, item := range candidates[1:] {
		if item.priority != bestPriority {
			break
		}
		if item.value != bestValue {
			return 0, false
		}
	}
	return bestValue, true
}

func skinBorderContentIDs(value any, skinID int64) (bool, map[string]bool) {
	contentIDs := map[string]bool{}
	hasBorder := false
	var inspectBorder func(any)
	inspectBorder = func(current any) {
		switch typed := current.(type) {
		case []any:
			for _, child := range typed {
				inspectBorder(child)
			}
		case map[string]any:
			if strings.TrimSpace(firstString(typed, "borderPath")) != "" {
				hasBorder = true
				if id := normalizedContentID(typed["contentId"]); id != "" {
					contentIDs[id] = true
				}
			}
			for _, child := range typed {
				inspectBorder(child)
			}
		}
	}
	for _, object := range catalogObjects(value) {
		if firstInt(object, "id", "skinId") != skinID {
			continue
		}
		if augments, ok := object["skinAugments"]; ok {
			inspectBorder(augments)
		}
		break
	}
	return hasBorder, contentIDs
}

func extractInventoryContentIDs(value any) map[string]bool {
	result := map[string]bool{}
	var walk func(any)
	walk = func(current any) {
		switch typed := current.(type) {
		case []any:
			for _, child := range typed {
				walk(child)
			}
		case map[string]any:
			if quantity, ok := numericValue(typed["quantity"]); !ok || quantity > 0 {
				for _, key := range []string{"contentId", "itemId", "id"} {
					if id := normalizedContentID(typed[key]); id != "" {
						result[id] = true
					}
				}
			}
			for _, child := range typed {
				walk(child)
			}
		}
	}
	walk(value)
	return result
}

func normalizedContentID(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.ToLower(strings.TrimSpace(typed))
	case float64:
		if typed == float64(int64(typed)) {
			return strconv.FormatInt(int64(typed), 10)
		}
	case json.Number:
		return typed.String()
	case int64:
		return strconv.FormatInt(typed, 10)
	case int:
		return strconv.Itoa(typed)
	}
	return ""
}

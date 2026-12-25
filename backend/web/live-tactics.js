/* R338 P3/P4：峡谷「对位与战术」与五维反制选人按需模块。
 * 仅在非海克斯的召唤师峡谷对局中由 section-loader 按需加载（0 字节进首屏），
 * 负责：
 *  1. 五维反制选人请求（/api/gameplay/draft-coach，签名不含未锁定预选英雄，防乱点）与顶栏胶囊；
 *  2. 「对位与战术」页签四大模块：5v5 阵容对抗横评（SVG 伤害比例条）、Top 5 反制推荐、
 *     1v1 对位深度战术（对线态势 + 时长走势 SVG + 差异高亮 9 符文与手动点击应用 + 针对装）、
 *     对位敌方技能冷却窗口与 26.24 版本改动折叠摘要。 */
(function (root, factory) {
  "use strict";
  const module_api = factory(root);
  if (typeof module === "object" && module.exports) {
    module.exports = module_api;
  } else {
    root.deepLegendsLiveTactics = module_api;
    root.deepLegendsSections?.register?.("live-tactics", () => {
      const live_data = root.deepLegendsGameAutoConfig?.state?.live;
      if (live_data?.available) {
        module_api.sync(live_data);
        root.deepLegendsGameAutoConfig?.renderLive?.("tactics");
      }
    });
  }
})(typeof window === "undefined" ? globalThis : window, function create_live_tactics_factory(default_root) {
  "use strict";

  const VALID_POSITIONS = new Set(["top", "jungle", "mid", "adc", "support"]);
  const ACTIVE_PHASES = new Set(["ChampSelect", "GameStart", "InProgress", "Reconnect"]);
  const FAILURE_BACKOFF_MS = 30_000;
  const POSITION_NAMES = Object.freeze({
    top: "上路",
    jungle: "打野",
    mid: "中路",
    adc: "下路",
    support: "辅助",
  });
  const NUMBER_FORMAT = new Intl.NumberFormat("zh-CN");

  function create_instance(deps_override = null) {
    function get_host() {
      if (deps_override) return deps_override;
      return default_root.deepLegendsGameAutoConfig || {};
    }

    function escape_html(value) {
      const host_escape = get_host().escapeHTML || default_root.deepLegendsRuntime?.escapeHTML;
      if (typeof host_escape === "function") return host_escape(value);
      return String(value ?? "").replace(/[&<>"']/g, (ch) => (
        { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[ch]
      ));
    }

    function norm_pos(value) {
      const host_norm = get_host().livePositionValue;
      if (typeof host_norm === "function") return host_norm(value);
      const raw = String(value || "").trim().toLowerCase();
      return ({ middle: "mid", bottom: "adc", utility: "support" })[raw] || raw;
    }

    function is_rift_mode(data) {
      if (!data || !ACTIVE_PHASES.has(String(data.phase || ""))) return false;
      const host = get_host();
      if (typeof host.liveAugmentRecommendationSource === "function" && host.liveAugmentRecommendationSource(data)) {
        return false;
      }
      const map_id = Number(data.mapId || 0);
      if (map_id === 12 || map_id === 30) return false;
      const mode = String(data.gameMode || "").trim().toUpperCase();
      if (["ARAM", "KIWI", "CHERRY", "ARENA"].includes(mode)) return false;
      return true;
    }

    function find_self(data) {
      return (data?.players || []).find((p) => p?.isCurrent) || null;
    }

    function is_own_locked(data, self) {
      if (!self) return false;
      if (String(data?.phase || "") !== "ChampSelect") return Number(self.championId) > 0;
      return self.championLocked === true;
    }

    function own_champion_id(data, self) {
      if (!self) return Number(data?.currentChampionId || data?.resolvedChampionId || 0);
      if (Number(self.championId) > 0) return Number(self.championId);
      if (self.championPickPending) return 0;
      return Number(self.championPickIntent || data?.currentChampionId || data?.resolvedChampionId || 0);
    }

    // 计算稳定分路：供 draft-coach 签名使用，未锁定时不依赖预选英雄的 primaryPosition 抖动。
    function stable_draft_position(data, self) {
      const direct = norm_pos(self?.position);
      if (VALID_POSITIONS.has(direct)) return direct;
      const host = get_host();
      const state = host.state || {};
      const locked = is_own_locked(data, self);
      const own_id = locked ? Number(self?.championId || 0) : 0;
      if (own_id > 0) {
        const mode = String(data?.gameMode || "").trim().toUpperCase();
        const map_id = Number(data?.mapId || 0);
        const override = norm_pos(state.livePositionOverride?.get?.(`${own_id}:${mode}:${map_id}`));
        if (VALID_POSITIONS.has(override)) return override;
      }
      if (locked && typeof host.effectiveSelfPosition === "function") {
        const eff = norm_pos(host.effectiveSelfPosition(data, self));
        if (VALID_POSITIONS.has(eff)) return eff;
      }
      if (String(data?.phase || "") !== "ChampSelect" && (Number(self?.spell1Id) === 11 || Number(self?.spell2Id) === 11)) {
        return "jungle";
      }
      if (locked) {
        const primary = norm_pos(self?.primaryPosition);
        if (VALID_POSITIONS.has(primary)) return primary;
      }
      return "";
    }

    function effective_position(data, self) {
      const host = get_host();
      if (typeof host.effectiveSelfPosition === "function") {
        const eff = norm_pos(host.effectiveSelfPosition(data, self));
        if (VALID_POSITIONS.has(eff)) return eff;
      }
      const direct = norm_pos(self?.position);
      if (VALID_POSITIONS.has(direct)) return direct;
      const own_id = own_champion_id(data, self);
      const mode = String(data?.gameMode || "").trim().toUpperCase();
      const map_id = Number(data?.mapId || 0);
      const override = own_id > 0 ? norm_pos(host.state?.livePositionOverride?.get?.(`${own_id}:${mode}:${map_id}`)) : "";
      if (VALID_POSITIONS.has(override)) return override;
      if (String(data?.phase || "") !== "ChampSelect" && (Number(self?.spell1Id) === 11 || Number(self?.spell2Id) === 11)) {
        return "jungle";
      }
      if (own_id > 0) {
        const rec_pos = norm_pos(host.liveRecommendationsFor?.(data)?.resolvedPosition);
        if (VALID_POSITIONS.has(rec_pos)) return rec_pos;
        const primary = norm_pos(self?.primaryPosition);
        if (VALID_POSITIONS.has(primary)) return primary;
      }
      return "";
    }

    function collect_locked_sides(data, self) {
      const players = Array.isArray(data?.players) ? data.players : [];
      const self_team = Number(self?.teamId || 0) || 100;
      const in_select = String(data?.phase || "") === "ChampSelect";
      const ally_locked = [];
      const enemy_locked = [];
      for (const p of players) {
        const cid = Number(p?.championId || 0);
        if (cid <= 0) continue;
        if (in_select && p.championLocked !== true) continue;
        const team = Number(p?.teamId || 0);
        if (p.isCurrent || p.isAlly || (team > 0 && team === self_team)) {
          if (!ally_locked.includes(cid)) ally_locked.push(cid);
        } else if (team > 0 && team !== self_team) {
          if (!enemy_locked.includes(cid)) enemy_locked.push(cid);
        }
      }
      ally_locked.sort((a, b) => a - b);
      enemy_locked.sort((a, b) => a - b);
      return { ally_locked, enemy_locked };
    }

    function collect_banned_ids(data) {
      const bans = new Set();
      for (const id of [...(data?.myTeamBans || []), ...(data?.theirTeamBans || [])]) {
        const num = Number(id || 0);
        if (num > 0) bans.add(num);
      }
      return [...bans].sort((a, b) => a - b);
    }

    function resolve_enemy_player(data, self, pos) {
      const host = get_host();
      const state = host.state || {};
      const in_select = String(data?.phase || "") === "ChampSelect";
      if (in_select && typeof host.laneMatchupContext === "function") {
        const ctx = host.laneMatchupContext(data);
        if (ctx?.enemy && Number(ctx.enemy.championId) > 0) return ctx.enemy;
      }
      const spec_mod = default_root.deepLegendsSpecialistRunes;
      if (spec_mod?.resolve_lane_enemy) {
        const lane = spec_mod.resolve_lane_enemy(state, data, norm_pos, host.laneMatchupContext, host.effectiveSelfPosition);
        if (lane?.enemy && Number(lane.enemy.championId) > 0) return lane.enemy;
      }
      const self_team = Number(self?.teamId || 0);
      const enemies = (data?.players || []).filter((p) => (
        !p?.isAlly && !p?.isCurrent
        && self_team > 0 && Number(p?.teamId || 0) > 0 && Number(p.teamId) !== self_team
        && Number(p?.championId || 0) > 0
        && (!in_select || p.championLocked === true)
      ));
      if (!enemies.length || !VALID_POSITIONS.has(pos)) return null;
      const manual_id = Number(state.manualLaneOpponent?.get?.(String(data?.gameId || "")) || 0);
      const manual = manual_id > 0 ? enemies.find((p) => Number(p.championId) === manual_id) : null;
      const known = enemies.find((p) => norm_pos(p.position) === pos);
      const inferred = enemies.find((p) => !norm_pos(p.position) && norm_pos(p.inferredPosition) === pos);
      const primary = enemies.find((p) => !norm_pos(p.position) && !norm_pos(p.inferredPosition) && norm_pos(p.primaryPosition) === pos);
      return manual || known || inferred || primary || null;
    }

    function current_tier() {
      const host = get_host();
      return String(host.liveRecommendationTier?.() || "emerald_plus");
    }

    // 构造反制选人请求上下文：签名严格排除我方未锁定的预选英雄 ID。
    function build_draft_coach_params(data) {
      if (!is_rift_mode(data)) return null;
      const self = find_self(data);
      const pos = stable_draft_position(data, self);
      const { ally_locked, enemy_locked } = collect_locked_sides(data, self);
      const banned_ids = collect_banned_ids(data);
      const enemy_player = resolve_enemy_player(data, self, pos);
      const enemy_id = Number(enemy_player?.championId || 0);
      const tier = current_tier();
      if (!ally_locked.length && !enemy_locked.length) return null;
      const signature = `${pos}|${enemy_id}|${ally_locked.join(",")}|${enemy_locked.join(",")}|${banned_ids.join(",")}|${tier}`;
      return {
        signature,
        position: pos,
        enemy_id,
        ally_locked,
        enemy_locked,
        banned_ids,
        tier,
        self,
        enemy_player,
      };
    }

    function draft_coach_signature(data) {
      return build_draft_coach_params(data)?.signature || "";
    }

    // 构造 1v1 对位战术请求上下文。
    function build_tactics_params(data) {
      if (!is_rift_mode(data)) return null;
      const self = find_self(data);
      const own_id = own_champion_id(data, self);
      const pos = effective_position(data, self);
      const enemy_player = resolve_enemy_player(data, self, pos);
      const enemy_id = Number(enemy_player?.championId || 0);
      if (own_id <= 0 || enemy_id <= 0) return null;
      const { ally_locked, enemy_locked } = collect_locked_sides(data, self);
      const ally_ids = ally_locked.includes(own_id) ? ally_locked : [...ally_locked, own_id].sort((a, b) => a - b);
      const enemy_ids = enemy_locked.includes(enemy_id) ? enemy_locked : [...enemy_locked, enemy_id].sort((a, b) => a - b);
      const tier = current_tier();
      const signature = `${own_id}|${enemy_id}|${pos}|${ally_ids.join(",")}|${enemy_ids.join(",")}|${tier}`;
      return {
        signature,
        champion_id: own_id,
        enemy_id,
        position: pos,
        ally_ids,
        enemy_ids,
        tier,
        self,
        enemy_player,
      };
    }

    async function ensure_draft_coach(data) {
      const host = get_host();
      const state = host.state;
      if (!state || state.destroyed || typeof host.api !== "function") return null;
      const params = build_draft_coach_params(data);
      if (!params) return null;
      const cache = (state.draftCoachCache ||= new Map());
      if (cache.has(params.signature)) return cache.get(params.signature);
      const flights = (state.draftCoachFlights ||= new Map());
      if (flights.has(params.signature)) return null;
      const failures = (state.draftCoachFailures ||= new Map());
      const failed_at = Number(failures.get(params.signature) || 0);
      if (failed_at > 0 && Date.now() - failed_at < FAILURE_BACKOFF_MS) return null;

      const gen = Number(state.liveGameGeneration || 0);
      const query = new URLSearchParams({
        position: params.position,
        enemyChampionId: String(params.enemy_id),
        allyChampionIds: params.ally_locked.join(","),
        enemyChampionIds: params.enemy_locked.join(","),
        bannedChampionIds: params.banned_ids.join(","),
        tier: params.tier,
      });
      flights.set(params.signature, Date.now());
      try {
        const res = await host.api(
          `/api/gameplay/draft-coach?${query}`,
          { priority: "low" },
          `live-draft-coach:${params.signature}`,
          15000,
        );
        if (state.destroyed || gen !== Number(state.liveGameGeneration || 0)) return null;
        if (res && typeof res === "object") {
          cache.set(params.signature, res);
          failures.delete(params.signature);
          host.renderLive?.("tactics");
          return res;
        }
      } catch (error) {
        if (!state.destroyed && gen === Number(state.liveGameGeneration || 0)) {
          const is_cancelled = error?.name === "RequestCancelled" || error?.name === "AbortError";
          if (!is_cancelled) failures.set(params.signature, Date.now());
        }
      } finally {
        flights.delete(params.signature);
      }
      return null;
    }

    async function ensure_tactics(data) {
      const host = get_host();
      const state = host.state;
      if (!state || state.destroyed || typeof host.api !== "function") return null;
      const params = build_tactics_params(data);
      if (!params) return null;
      const cache = (state.tacticsCache ||= new Map());
      if (cache.has(params.signature)) return cache.get(params.signature);
      const flights = (state.tacticsFlights ||= new Map());
      if (flights.has(params.signature)) return null;
      const failures = (state.tacticsFailures ||= new Map());
      const failed_at = Number(failures.get(params.signature) || 0);
      if (failed_at > 0 && Date.now() - failed_at < FAILURE_BACKOFF_MS) return null;

      const gen = Number(state.liveGameGeneration || 0);
      const query = new URLSearchParams({
        championId: String(params.champion_id),
        enemyChampionId: String(params.enemy_id),
        position: params.position,
        allyChampionIds: params.ally_ids.join(","),
        enemyChampionIds: params.enemy_ids.join(","),
        tier: params.tier,
      });
      flights.set(params.signature, Date.now());
      if (state.recommendationTab === "insight") host.renderLive?.("tactics");
      try {
        const res = await host.api(
          `/api/gameplay/tactics?${query}`,
          {},
          `live-tactics:${params.signature}`,
          18000,
        );
        if (state.destroyed || gen !== Number(state.liveGameGeneration || 0)) return null;
        if (res && typeof res === "object") {
          cache.set(params.signature, res);
          failures.delete(params.signature);
          host.ensurePerks?.();
          host.ensureItems?.();
          host.ensureSummonerSpells?.();
          host.renderLive?.("tactics");
          return res;
        }
      } catch (error) {
        if (!state.destroyed && gen === Number(state.liveGameGeneration || 0)) {
          const is_cancelled = error?.name === "RequestCancelled" || error?.name === "AbortError";
          if (!is_cancelled) failures.set(params.signature, Date.now());
          if (state.recommendationTab === "insight") host.renderLive?.("tactics");
        }
      } finally {
        flights.delete(params.signature);
      }
      return null;
    }

    function sync(data) {
      if (!is_rift_mode(data)) return;
      const state = get_host().state;
      const self = find_self(data);
      const locked = is_own_locked(data, self);
      const { enemy_locked } = collect_locked_sides(data, self);
      // 未锁人且敌方已锁定英雄，或用户正在查看「对位与战术」页签时拉取反制/阵容数据。
      if ((!locked && enemy_locked.length > 0) || state?.recommendationTab === "insight") {
        void ensure_draft_coach(data);
      }
      if (state?.recommendationTab === "insight") {
        void ensure_tactics(data);
      }
    }

    function on_tab_activate(data) {
      if (!is_rift_mode(data)) return;
      void ensure_draft_coach(data);
      void ensure_tactics(data);
    }

    function reset(state_arg) {
      const target_state = state_arg || get_host().state;
      if (!target_state) return;
      for (const key of [
        "draftCoachCache",
        "draftCoachFlights",
        "draftCoachFailures",
        "tacticsCache",
        "tacticsFlights",
        "tacticsFailures",
      ]) {
        target_state[key]?.clear?.();
      }
    }

    function format_pct(value) {
      const num = Number(value);
      if (!Number.isFinite(num)) return "—";
      return `${num.toFixed(1).replace(/\.0$/, "")}%`;
    }

    function format_delta(value) {
      const num = Number(value);
      if (!Number.isFinite(num)) return "";
      const sign = num > 0 ? "+" : "";
      return `${sign}${num.toFixed(1)}%`;
    }

    function format_games(value) {
      const num = Math.round(Number(value) || 0);
      return num > 0 ? `${NUMBER_FORMAT.format(num)} 场` : "";
    }

    function champion_name(id, fallback = "") {
      if (fallback) return String(fallback);
      const host = get_host();
      if (typeof host.championDisplayName === "function") return host.championDisplayName(id) || `英雄 ${id}`;
      return `英雄 ${id}`;
    }

    function champion_icon(id, name, size = "small") {
      const host = get_host();
      if (typeof host.iconFigure === "function") return host.iconFigure("champion", id, name, size, false);
      return `<span class="game-icon is-${escape_html(size)}"><img data-champion="${Number(id) || 0}" alt="${escape_html(name)}"></span>`;
    }

    function item_icon(id) {
      const host = get_host();
      if (typeof host.renderItemIcon === "function") return host.renderItemIcon(id);
      return `<span class="item-option-button" data-item-id="${Number(id) || 0}">${Number(id) || 0}</span>`;
    }

    function spell_icons(spell1_id, spell2_id) {
      const host = get_host();
      if (typeof host.renderRuneSpellIcons === "function") {
        return host.renderRuneSpellIcons({ spell1Id: spell1_id, spell2Id: spell2_id });
      }
      const pair = [Number(spell1_id), Number(spell2_id)].filter((id) => id > 0);
      return pair.map((id) => `<span class="item-option-button" data-spell-id="${id}">${id}</span>`).join("");
    }

    function normalize_rec_tags(rec) {
      if (Array.isArray(rec?.tags) && rec.tags.length) {
        return rec.tags.map((t) => String(t || "").trim()).filter(Boolean);
      }
      const list = [];
      const delta = Number(rec?.counterDelta);
      if (Number.isFinite(delta) && delta !== 0) list.push(`克制 ${format_delta(delta)}`);
      const pro_games = Number(rec?.proGames || 0);
      const pro_wins = Number(rec?.proWins || 0);
      if (pro_games > 0) list.push(`职业 ${pro_wins}胜${Math.max(0, pro_games - pro_wins)}负`);
      if (rec?.synergyPartnerName) list.push(`搭 ${rec.synergyPartnerName}`);
      if (Number(rec?.masteryLevel || 0) >= 5) list.push("熟练");
      return list;
    }

    // 顶栏右上角反制推荐胶囊（我方未锁人、敌方已锁 >= 1 人且 draft-coach 已返回推荐）。
    function render_topbar_pills(data) {
      if (!is_rift_mode(data) || String(data?.phase || "") !== "ChampSelect") return "";
      const self = find_self(data);
      if (is_own_locked(data, self)) return "";
      const params = build_draft_coach_params(data);
      if (!params || !params.enemy_locked.length) return "";
      const state = get_host().state;
      const coach = state?.draftCoachCache?.get?.(params.signature);
      const recs = Array.isArray(coach?.recommendations) ? coach.recommendations.filter((r) => Number(r?.championId) > 0) : [];
      if (!recs.length) return "";
      const pills = recs.slice(0, 4).map((rec) => {
        const cid = Number(rec.championId);
        const name = champion_name(cid, rec.championName);
        const tags = normalize_rec_tags(rec);
        const delta = Number.isFinite(Number(rec.counterDelta)) && Number(rec.counterDelta) !== 0
          ? Number(rec.counterDelta)
          : (Number.isFinite(Number(rec.winRate)) ? Number(rec.winRate) - 50 : 0);
        const metric_text = delta !== 0 ? format_delta(delta) : format_pct(rec.winRate);
        const badge_tag = tags.find((t) => /职业|熟练|搭|补/.test(t)) || "";
        const short_badge = badge_tag ? (badge_tag.includes("职业") ? "职业" : badge_tag.includes("熟练") ? "熟练" : badge_tag.slice(0, 3)) : "";
        const tip = [name, ...tags].filter(Boolean).join(" · ");
        return `<div class="draft-coach-pill" data-draft-pill="${cid}" aria-label="${escape_html(tip)}" data-tooltip="${escape_html(tip)}">${champion_icon(cid, name, "small")}<span class="draft-coach-pill-metric">${escape_html(metric_text)}</span>${short_badge ? `<b class="draft-coach-pill-tag">${escape_html(short_badge)}</b>` : ""}</div>`;
      }).join("");
      return `<div class="draft-coach-pills" data-draft-coach-pills aria-label="反制推荐">${pills}</div>`;
    }

    // 归一化三色伤害占比为 0..100 整数（总和 100），兼容扁平与嵌套 damage 对象。
    function normalize_damage_split(side) {
      if (!side || typeof side !== "object") return null;
      const src = side.damage && typeof side.damage === "object" ? side.damage : side;
      let phys = Number(src.physicalPct ?? src.physicalShare ?? src.physical ?? src.adPct ?? src.ad ?? 0);
      let magic = Number(src.magicPct ?? src.magicShare ?? src.magic ?? src.apPct ?? src.ap ?? 0);
      let true_dmg = Number(src.truePct ?? src.trueShare ?? src.true ?? src.trueDamagePct ?? 0);
      if (!Number.isFinite(phys)) phys = 0;
      if (!Number.isFinite(magic)) magic = 0;
      if (!Number.isFinite(true_dmg)) true_dmg = 0;
      const sum = phys + magic + true_dmg;
      if (sum <= 0) return null;
      const scale = sum <= 1.05 ? 100 : 100 / sum;
      const ad_pct = Math.max(0, Math.min(100, Math.round(phys * scale)));
      const ap_pct = Math.max(0, Math.min(100 - ad_pct, Math.round(magic * scale)));
      const tr_pct = Math.max(0, 100 - ad_pct - ap_pct);
      return { ad_pct, ap_pct, tr_pct };
    }

    function read_tag_list(raw) {
      if (!Array.isArray(raw)) return [];
      return raw.map((item) => (typeof item === "string" ? item : item?.label || item?.text || "")).map((s) => String(s || "").trim()).filter(Boolean);
    }

    // 模块 1：双方 5v5 阵容对抗横评卡（纯 SVG 三色条，0 内联 style）。
    function render_comp_card(team_analysis) {
      if (!team_analysis || typeof team_analysis !== "object") return "";
      const ally = team_analysis.ally;
      const enemy = team_analysis.enemy;
      const ally_split = normalize_damage_split(ally);
      const enemy_split = normalize_damage_split(enemy);
      const ally_tags = read_tag_list(ally?.tags || ally?.labels || ally?.traits);
      const enemy_tags = read_tag_list(enemy?.tags || enemy?.labels || enemy?.traits);
      const tips = read_tag_list(team_analysis.counterTips || team_analysis.tips || team_analysis.advice);
      if (!ally_split && !enemy_split && !ally_tags.length && !enemy_tags.length && !tips.length) return "";

      const render_side = (label, tone, split, tags) => {
        const bar_svg = split
          ? `<svg class="tactics-dmg-svg" viewBox="0 0 100 8" preserveAspectRatio="none" role="img" aria-label="${escape_html(`${label}物理 ${split.ad_pct}% · 法术 ${split.ap_pct}% · 真实 ${split.tr_pct}%`)}">${split.ad_pct > 0 ? `<rect class="tactics-dmg-ad" x="0" y="0" width="${split.ad_pct}" height="8"></rect>` : ""}${split.ap_pct > 0 ? `<rect class="tactics-dmg-ap" x="${split.ad_pct}" y="0" width="${split.ap_pct}" height="8"></rect>` : ""}${split.tr_pct > 0 ? `<rect class="tactics-dmg-true" x="${split.ad_pct + split.ap_pct}" y="0" width="${split.tr_pct}" height="8"></rect>` : ""}</svg><div class="tactics-dmg-legend"><span class="is-ad">物理 ${split.ad_pct}%</span><span class="is-ap">法术 ${split.ap_pct}%</span><span class="is-true">真实 ${split.tr_pct}%</span></div>`
          : "";
        const tag_html = tags.length ? `<div class="tactics-tag-row">${tags.slice(0, 5).map((t) => `<span class="tactics-tag">${escape_html(t)}</span>`).join("")}</div>` : "";
        return `<div class="tactics-comp-side is-${tone}"><div class="tactics-side-head"><strong>${escape_html(label)}</strong></div>${bar_svg}${tag_html}</div>`;
      };

      const tips_html = tips.length
        ? `<div class="tactics-tips" aria-label="本局应对建议">${tips.slice(0, 5).map((t) => `<span class="tactics-tip-chip">${escape_html(t)}</span>`).join("")}</div>`
        : "";

      return `<section class="tactics-card tactics-comp-card" data-tactics-section="comp"><header class="tactics-card-head"><h3>双方阵容对抗</h3>${tips_html}</header><div class="tactics-comp-grid">${render_side("我方阵容", "ally", ally_split, ally_tags)}${render_side("敌方阵容", "enemy", enemy_split, enemy_tags)}</div></section>`;
    }

    // 模块 2：未锁人 Top 5 反制选人推荐卡（锁定后自动收起为折叠条）。
    function render_draft_card(data, coach, own_locked) {
      if (String(data?.phase || "") !== "ChampSelect") return "";
      const recs = Array.isArray(coach?.recommendations) ? coach.recommendations.filter((r) => Number(r?.championId) > 0).slice(0, 5) : [];
      if (!recs.length) return "";

      const rows_html = recs.map((rec, idx) => {
        const cid = Number(rec.championId);
        const name = champion_name(cid, rec.championName);
        const tags = normalize_rec_tags(rec);
        const delta = Number.isFinite(Number(rec.counterDelta)) && Number(rec.counterDelta) !== 0
          ? Number(rec.counterDelta)
          : (Number.isFinite(Number(rec.winRate)) ? Number(rec.winRate) - 50 : 0);
        const delta_tone = delta > 0 ? "is-strong" : delta < 0 ? "is-weak" : "is-even";
        const pro_list = Array.isArray(rec.proPlayers) ? rec.proPlayers : (Array.isArray(rec.pro?.players) ? rec.pro.players : []);
        const pro_players = pro_list.length ? pro_list.slice(0, 3).join(" / ") : "";
        const games_copy = format_games(rec.games ?? rec.counterGames);
        return `<article class="tactics-draft-row" data-draft-rec="${cid}"><b class="tactics-draft-rank">${idx + 1}</b>${champion_icon(cid, name, "small")}<div class="tactics-draft-copy"><div class="tactics-draft-name"><strong>${escape_html(name)}</strong>${pro_players ? `<small class="tactics-pro-names">${escape_html(pro_players)}</small>` : ""}</div><div class="tactics-tag-row">${tags.slice(0, 4).map((t) => `<span class="tactics-tag">${escape_html(t)}</span>`).join("")}</div></div><div class="tactics-draft-metrics"><strong class="tactics-delta ${delta_tone}">${escape_html(format_delta(delta))}</strong><small>${escape_html(format_pct(rec.winRate))}${games_copy ? ` · ${escape_html(games_copy)}` : ""}</small></div></article>`;
      }).join("");

      if (own_locked) {
        return `<section class="tactics-card tactics-draft-card is-collapsed" data-tactics-section="draft"><details class="tactics-draft-collapse"><summary>已锁定英雄 · 展开反制选人参考（前 ${recs.length} 位）</summary><div class="tactics-draft-list">${rows_html}</div></details></section>`;
      }
      const pos_label = POSITION_NAMES[norm_pos(coach?.position)] || "";
      return `<section class="tactics-card tactics-draft-card" data-tactics-section="draft"><header class="tactics-card-head"><h3>反制选人推荐${pos_label ? ` · ${escape_html(pos_label)}` : ""}</h3><span class="tactics-head-meta">前 ${recs.length} 位</span></header><div class="tactics-draft-list">${rows_html}</div></section>`;
    }

    function format_advantage_badge(label, value) {
      if (value === null || value === undefined || value === "") return "";
      const text = String(value).trim().toLowerCase();
      if (text === "self" || text === "advantage") return `<span class="tactics-adv-badge is-strong">${escape_html(label)}优势</span>`;
      if (text === "enemy" || text === "disadvantage") return `<span class="tactics-adv-badge is-weak">${escape_html(label)}劣势</span>`;
      if (text === "even") return `<span class="tactics-adv-badge is-even">${escape_html(label)}均势</span>`;
      const num = Number(value);
      if (!Number.isFinite(num)) return "";
      if (num >= 25 && num <= 100) {
        const tone = num > 50 ? "is-strong" : num < 50 ? "is-weak" : "is-even";
        return `<span class="tactics-adv-badge ${tone}">${escape_html(label)} ${escape_html(format_pct(num))}</span>`;
      }
      if (num === 0) return "";
      const tone = num > 0 ? "is-strong" : "is-weak";
      return `<span class="tactics-adv-badge ${tone}">${escape_html(label)} ${escape_html(format_delta(num))}</span>`;
    }

    // 前/中/后期时长胜率走势 SVG 柱状+折线图（0 inline style）。
    function render_game_lengths_svg(lengths) {
      const valid = (Array.isArray(lengths) ? lengths : []).filter((row) => Number.isFinite(Number(row?.winRate)) && Number(row.winRate) > 0).slice(0, 6);
      if (!valid.length) return "";
      const count = valid.length;
      const width = 220;
      const height = 56;
      const pad_x = 16;
      const usable_w = width - pad_x * 2;
      const step = count > 1 ? usable_w / (count - 1) : 0;
      const bar_w = Math.min(24, Math.max(12, Math.floor(usable_w / Math.max(count, 1) * 0.55)));
      const y_of = (wr) => {
        const clamped = Math.max(35, Math.min(65, Number(wr)));
        return Math.round(height - 6 - ((clamped - 35) / 30) * (height - 14));
      };
      const mid_y = y_of(50);
      const points = [];
      const bars = valid.map((row, idx) => {
        const cx = count === 1 ? Math.round(width / 2) : Math.round(pad_x + idx * step);
        const cy = y_of(row.winRate);
        const h = Math.max(4, height - 6 - cy);
        const tone = Number(row.winRate) >= 50 ? "is-strong" : "is-weak";
        points.push(`${cx},${cy}`);
        return `<rect class="tactics-length-bar ${tone}" x="${Math.round(cx - bar_w / 2)}" y="${cy}" width="${bar_w}" height="${h}" rx="2"></rect>`;
      }).join("");
      const line = points.length >= 2 ? `<polyline class="tactics-length-line" points="${points.join(" ")}" fill="none"></polyline>` : "";
      const dots = points.map((pt) => {
        const [x, y] = pt.split(",");
        return `<circle class="tactics-length-dot" cx="${x}" cy="${y}" r="2.5"></circle>`;
      }).join("");
      const labels = valid.map((row) => {
        const mins = Number(row.minutes ?? row.gameLength ?? 0);
        const label = row.label || (mins > 0 ? `${mins}分` : "前期");
        const wr = Number(row.winRate);
        const tone = wr >= 50 ? "is-strong" : "is-weak";
        return `<div class="tactics-length-cell"><b class="${tone}">${escape_html(format_pct(wr))}</b><small>${escape_html(label)}</small></div>`;
      }).join("");
      return `<div class="tactics-length-wrap"><svg class="tactics-length-svg" viewBox="0 0 ${width} ${height}" role="img" aria-label="对局时长胜率走势"><line class="tactics-length-midline" x1="4" y1="${mid_y}" x2="${width - 4}" y2="${mid_y}"></line>${bars}${line}${dots}</svg><div class="tactics-length-labels">${labels}</div></div>`;
    }

    function lookup_perk_meta(perk_id) {
      const perks_data = get_host().state?.perks;
      if (!perks_data) return null;
      const target_id = Number(perk_id);
      const flat = [...(perks_data.perks || [])];
      for (const s of perks_data.styles || []) {
        for (const slot of s.slots || []) flat.push(...(slot.perks || []));
      }
      for (const slot of perks_data.statModSlots || []) flat.push(...(slot.perks || []));
      return flat.find((p) => Number(p?.id) === target_id) || null;
    }

    function perk_icon_html(perk_id, is_diff) {
      const host = get_host();
      const id = Number(perk_id);
      const meta = lookup_perk_meta(id);
      const name = meta?.name || `符文 ${id}`;
      const tip = is_diff ? `${name} · 对位专属调整` : name;
      const icon = meta?.iconPath && typeof host.assetIcon === "function"
        ? host.assetIcon(meta.iconPath, name, "rune", false)
        : (typeof host.iconFigure === "function" ? host.iconFigure("perk", id, name, "rune", false) : `<span class="game-icon is-rune"><span>${id}</span></span>`);
      return `<span class="tactics-perk${is_diff ? " is-diff" : ""}" data-tactics-perk="${id}" data-tooltip="${escape_html(tip)}" aria-label="${escape_html(tip)}">${icon}${is_diff ? '<i class="tactics-perk-diff-badge">换</i>' : ""}</span>`;
    }

    function style_icon_html(style_id) {
      const names = { 8000: "precision", 8100: "domination", 8200: "sorcery", 8300: "inspiration", 8400: "resolve" };
      const labels = { 8000: "精密", 8100: "主宰", 8200: "巫术", 8300: "启迪", 8400: "坚决" };
      const id = Number(style_id);
      const file = names[id];
      const label = labels[id] || "符文系";
      if (!file) return `<span class="tactics-style-label">${escape_html(label)}</span>`;
      return `<span class="game-icon is-rune-style" data-tooltip="${escape_html(label)}"><img src="/rune-styles/${file}.svg" alt="${escape_html(label)}" loading="lazy" decoding="async"></span>`;
    }

    function extract_item_ids(list, first_bundle_only = true) {
      const ids = [];
      for (const entry of Array.isArray(list) ? list : []) {
        if (typeof entry === "number" || typeof entry === "string") {
          const n = Number(entry);
          if (Number.isInteger(n) && n > 0 && !ids.includes(n)) ids.push(n);
        } else if (entry && (Array.isArray(entry.itemIds) || Array.isArray(entry.ids))) {
          for (const raw of (Array.isArray(entry.itemIds) ? entry.itemIds : entry.ids)) {
            const n = Number(raw);
            if (Number.isInteger(n) && n > 0 && !ids.includes(n)) ids.push(n);
          }
          if (first_bundle_only) break;
        } else if (entry && typeof entry === "object") {
          const n = Number(entry.itemId || entry.id || 0);
          if (Number.isInteger(n) && n > 0 && !ids.includes(n)) ids.push(n);
        }
      }
      return ids;
    }

    // 模块 3：本局 1v1 对位深度战术与针对构筑卡。
    function render_matchup_card(data, params, tactics) {
      if (!params) return "";
      const own_name = champion_name(params.champion_id, params.self?.championName);
      const enemy_name = champion_name(params.enemy_id, params.enemy_player?.championName);
      const pos_label = POSITION_NAMES[params.position] || "";
      const switch_btn = `<button type="button" class="rune-matchup-switch" data-lane-matchup-switch aria-haspopup="menu" aria-label="切换本局对位英雄">${champion_icon(params.enemy_id, enemy_name, "small")}<span>切换对位</span></button>`;
      const header = `<header class="tactics-card-head"><div class="tactics-vs-title">${champion_icon(params.champion_id, own_name, "small")}<strong>${escape_html(own_name)}</strong><span class="tactics-vs-sep">vs</span>${champion_icon(params.enemy_id, enemy_name, "small")}<strong>${escape_html(enemy_name)}</strong>${pos_label ? `<span class="tactics-tag">${escape_html(pos_label)}</span>` : ""}</div>${switch_btn}</header>`;

      const state = get_host().state;
      const loading = Boolean(state?.tacticsFlights?.has?.(params.signature));
      if (!tactics) {
        const copy = loading ? "正在读取本局对位战术与针对构筑…" : "暂无本局对位战术数据";
        return `<section class="tactics-card tactics-matchup-card" data-tactics-section="matchup">${header}<p class="tactics-empty-copy">${escape_html(copy)}</p></section>`;
      }

      const matchup = tactics.matchup || {};
      if (matchup.available === false) {
        return `<section class="tactics-card tactics-matchup-card" data-tactics-section="matchup">${header}<p class="tactics-empty-copy">当前对位暂无足够样本</p></section>`;
      }

      // (a) 对线态势速览 + 时长走势
      const wr = Number(matchup.winRate);
      const wr_tone = Number.isFinite(wr) ? (wr > 50 ? "is-strong" : wr < 50 ? "is-weak" : "is-even") : "is-even";
      const games_copy = format_games(matchup.games);
      const lane_badge = format_advantage_badge("线权", matchup.laneAdvantage);
      const solo_badge = format_advantage_badge("单杀", matchup.soloKillAdvantage);
      const lengths_html = render_game_lengths_svg(matchup.gameLengths);
      const overview_html = `<div class="tactics-matchup-overview"><div class="tactics-overview-stats">${Number.isFinite(wr) && wr > 0 ? `<div class="tactics-wr-block"><strong class="${wr_tone}">${escape_html(format_pct(wr))}</strong><span>对位胜率${games_copy ? ` · ${escape_html(games_copy)}` : ""}</span></div>` : ""}<div class="tactics-adv-row">${lane_badge}${solo_badge}</div></div>${lengths_html}</div>`;

      // (b) 对位专属 9 符文方案 + 差异高亮 + 一键应用按钮（严格仅用户点击写入）
      let rune_html = "";
      const rp = matchup.runePage;
      const perks_list = Array.isArray(rp?.selectedPerkIds) ? rp.selectedPerkIds.map(Number).filter((id) => id > 0) : [];
      if (rp && perks_list.length >= 6) {
        const diff_set = new Set((rp.diffPerkIds || []).map(Number).filter((id) => id > 0));
        const stat_mods = Array.isArray(rp.statModIds) && rp.statModIds.length === 3
          ? rp.statModIds.map(Number)
          : (perks_list.length >= 9 ? perks_list.slice(-3) : []);
        const primary_perks = perks_list.slice(0, 4);
        const sub_perks = perks_list.slice(4, 6);
        const can_apply = String(data?.phase || "") === "ChampSelect" && Number(rp.primaryStyleId) > 0 && Number(rp.subStyleId) > 0;
        const spells_html = spell_icons(rp.spell1Id, rp.spell2Id);
        const rune_meta = [
          Number(rp.winRate) > 0 ? `胜率 ${format_pct(rp.winRate)}` : "",
          Number(rp.pickRate) > 0 ? `选用 ${format_pct(rp.pickRate)}` : "",
          format_games(rp.games),
        ].filter(Boolean).join(" · ");
        const diff_hint = diff_set.size > 0 ? `<span class="tactics-diff-count">已标出 ${diff_set.size} 处对位微调</span>` : "";
        rune_html = `<div class="tactics-rune-block" data-tactics-rune-block><div class="tactics-subhead"><div><strong>对位专属符文</strong>${rp.title ? `<small>${escape_html(rp.title)}</small>` : ""}${rune_meta ? `<small>${escape_html(rune_meta)}</small>` : ""}${diff_hint}</div><button type="button" class="button button-primary tactics-apply-runes" data-tactics-apply-runes="${escape_html(params.signature)}"${can_apply ? "" : " disabled"}>${can_apply ? "应用此符文" : "仅英雄选择阶段可应用"}</button></div><div class="tactics-rune-strip"><div class="tactics-rune-group">${style_icon_html(rp.primaryStyleId)}${primary_perks.map((id) => perk_icon_html(id, diff_set.has(id))).join("")}</div><div class="tactics-rune-group">${style_icon_html(rp.subStyleId)}${sub_perks.map((id) => perk_icon_html(id, diff_set.has(id))).join("")}</div>${stat_mods.length ? `<div class="tactics-rune-group is-shards">${stat_mods.map((id) => perk_icon_html(id, diff_set.has(id))).join("")}</div>` : ""}${spells_html ? `<div class="tactics-rune-spells">${spells_html}</div>` : ""}</div></div>`;
      }

      // (c) 针对装建议：出门装、鞋子、核心装、功能针对散件
      const starter_ids = extract_item_ids(matchup.starterItems, true).slice(0, 4);
      const boot_ids = extract_item_ids(matchup.boots, false).slice(0, 3);
      const core_ids = extract_item_ids(matchup.coreItems, true).slice(0, 5);
      const raw_sit = Array.isArray(matchup.situationalItems) && matchup.situationalItems.length
        ? matchup.situationalItems
        : (Array.isArray(tactics.situationalItems) ? tactics.situationalItems : []);
      const sit_rows = raw_sit
        .map((item) => ({
          item_id: Number(item?.itemId || item?.id || (Array.isArray(item?.itemIds) ? item.itemIds[0] : 0) || 0),
          reason: String(item?.reason || item?.tag || item?.label || "").trim(),
        }))
        .filter((item) => item.item_id > 0)
        .slice(0, 5);

      const group_html = (title, ids) => ids.length
        ? `<div class="tactics-item-group"><span class="tactics-item-label">${escape_html(title)}</span><div class="tactics-item-icons">${ids.map((id) => item_icon(id)).join("")}</div></div>`
        : "";
      const sit_html = sit_rows.length
        ? `<div class="tactics-situational"><span class="tactics-item-label">针对散件</span><div class="tactics-sit-list">${sit_rows.map((row) => `<div class="tactics-sit-chip">${item_icon(row.item_id)}${row.reason ? `<span>${escape_html(row.reason)}</span>` : ""}</div>`).join("")}</div></div>`
        : "";
      const items_html = (starter_ids.length || boot_ids.length || core_ids.length || sit_rows.length)
        ? `<div class="tactics-items-block" data-tactics-items><div class="tactics-items-row">${group_html("出门装", starter_ids)}${group_html("鞋子", boot_ids)}${group_html("核心装", core_ids)}</div>${sit_html}</div>`
        : "";

      return `<section class="tactics-card tactics-matchup-card" data-tactics-section="matchup">${header}${overview_html}${rune_html}${items_html}</section>`;
    }

    function format_cooldowns(values) {
      const nums = (Array.isArray(values) ? values : []).map(Number).filter((n) => Number.isFinite(n) && n > 0);
      while (nums.length > 5 && nums[nums.length - 1] === nums[nums.length - 2]) nums.pop();
      const sliced = nums.slice(0, 5);
      if (!sliced.length) return "—";
      const fmt = (n) => (Number.isInteger(n) ? String(n) : n.toFixed(1).replace(/\.0$/, ""));
      if (sliced.every((n) => n === sliced[0])) return `${fmt(sliced[0])}s`;
      return `${sliced.map(fmt).join("/")}s`;
    }

    function normalize_patch_entry(entry, fallback_role) {
      if (!entry) return null;
      if (typeof entry === "string") {
        const text = entry.trim();
        return text ? { role: fallback_role, title: fallback_role, trend: "", lines: [text] } : null;
      }
      if (Array.isArray(entry)) {
        const lines = entry.map((x) => (typeof x === "string" ? x : x?.summary || x?.text || x?.description || "")).map((s) => String(s || "").trim()).filter(Boolean);
        return lines.length ? { role: fallback_role, title: fallback_role, trend: "", lines } : null;
      }
      if (typeof entry === "object") {
        const title = String(entry.championName || entry.name || fallback_role).trim();
        const trend = String(entry.trend || entry.direction || entry.type || "").trim().toLowerCase();
        const lines = [];
        if (Array.isArray(entry.summary)) {
          for (const s of entry.summary) if (String(s || "").trim()) lines.push(String(s).trim());
        } else if (entry.summary) {
          lines.push(String(entry.summary).trim());
        }
        for (const list of [entry.changes, entry.details, entry.lines, entry.items]) {
          if (!Array.isArray(list)) continue;
          for (const item of list) {
            const text = typeof item === "string" ? item : item?.summary || item?.text || item?.detail || "";
            if (String(text).trim()) lines.push(String(text).trim());
          }
        }
        const unique_lines = [...new Set(lines)].filter(Boolean);
        if (!unique_lines.length) return null;
        return { role: fallback_role, title, trend, lines: unique_lines };
      }
      return null;
    }

    // 模块 4：对位敌人技能冷却窗口 & 26.24 版本改动提醒。
    function render_intel_card(tactics) {
      if (!tactics) return "";
      const abilities = (Array.isArray(tactics.enemyAbilities) ? tactics.enemyAbilities : [])
        .filter((ab) => ab && (ab.slot || ab.name))
        .slice(0, 4);
      const pc = tactics.patchChanges || null;
      let self_patch = null;
      let enemy_patch = null;
      let patch_version = "26.24";
      if (Array.isArray(pc)) {
        for (const item of pc) {
          if (!item || typeof item !== "object") continue;
          if (item.version) patch_version = String(item.version);
          if (String(item.side || "").toLowerCase() === "self" && !self_patch) self_patch = normalize_patch_entry(item, "我方英雄");
          else if (String(item.side || "").toLowerCase() === "enemy" && !enemy_patch) enemy_patch = normalize_patch_entry(item, "对位敌方");
        }
      } else if (pc && typeof pc === "object") {
        if (pc.version) patch_version = String(pc.version);
        self_patch = normalize_patch_entry(pc.self, "我方英雄");
        enemy_patch = normalize_patch_entry(pc.enemy, "对位敌方");
      }
      if (!abilities.length && !self_patch && !enemy_patch) return "";

      const host = get_host();
      const abilities_html = abilities.length
        ? `<div class="tactics-abilities-block"><header class="tactics-card-head"><h3>敌方技能冷却窗口</h3></header><div class="tactics-abilities-grid">${abilities.map((ab) => {
            const slot = String(ab.slot || "").toUpperCase();
            const name = String(ab.name || `${slot} 技能`);
            const cd_text = format_cooldowns(ab.cooldowns);
            const icon = ab.iconPath && typeof host.assetIcon === "function"
              ? host.assetIcon(ab.iconPath, name, "small", false)
              : `<span class="tactics-skill-slot">${escape_html(slot)}</span>`;
            return `<article class="tactics-ability-item" data-ability-slot="${escape_html(slot)}">${icon}<div class="tactics-ability-copy"><div class="tactics-ability-head"><b>${escape_html(slot)}</b><span>${escape_html(name)}</span></div><small class="tactics-ability-cd">${escape_html(cd_text)}</small></div></article>`;
          }).join("")}</div></div>`
        : "";

      let patch_html = "";
      const hits = [self_patch, enemy_patch].filter(Boolean);
      if (hits.length) {
        const version = patch_version;
        const hit_names = hits.map((h) => h.title).join(" / ");
        const trend_label = (t) => (t === "buff" ? "加强" : t === "nerf" ? "削弱" : t === "adjust" || t === "adjusted" ? "调整" : "");
        const body_html = hits.map((h) => {
          const tl = trend_label(h.trend);
          const tone = h.trend === "buff" ? "is-strong" : h.trend === "nerf" ? "is-weak" : "is-even";
          return `<div class="tactics-patch-hero"><div class="tactics-patch-hero-head"><strong>${escape_html(h.title)}</strong>${tl ? `<span class="tactics-adv-badge ${tone}">${escape_html(tl)}</span>` : ""}</div><ul>${h.lines.slice(0, 6).map((line) => `<li>${escape_html(line)}</li>`).join("")}</ul></div>`;
        }).join("");
        patch_html = `<details class="tactics-patch-details" data-tactics-patch><summary>${escape_html(version)} 版本改动提醒 · ${escape_html(hit_names)}</summary><div class="tactics-patch-body">${body_html}</div></details>`;
      }

      return `<section class="tactics-card tactics-intel-card" data-tactics-section="intel">${abilities_html}${patch_html}</section>`;
    }

    // 渲染完整「对位与战术」面板顶部四大模块（位于队伍战绩列表上方）。
    function render(data) {
      if (!is_rift_mode(data)) return "";
      const state = get_host().state;
      if (!state) return "";
      const self = find_self(data);
      const locked = is_own_locked(data, self);
      const draft_params = build_draft_coach_params(data);
      const tactics_params = build_tactics_params(data);
      const coach = draft_params ? state.draftCoachCache?.get?.(draft_params.signature) || null : null;
      const tactics = tactics_params ? state.tacticsCache?.get?.(tactics_params.signature) || null : null;

      // 在选人未锁定时按防乱点签名确保已拉取反制推荐；查看页签时按需拉取 1v1 对位战术。
      if (draft_params && !coach && ((!locked && draft_params.enemy_locked.length > 0) || state.recommendationTab === "insight")) {
        void ensure_draft_coach(data);
      }
      if (tactics_params && !tactics && state.recommendationTab === "insight") {
        void ensure_tactics(data);
      }

      const team_analysis = tactics?.teamAnalysis || coach?.teamAnalysis || null;
      const sections = [
        render_comp_card(team_analysis),
        render_draft_card(data, coach, locked),
        render_matchup_card(data, tactics_params, tactics),
        render_intel_card(tactics),
      ].filter(Boolean);

      if (!sections.length) return "";
      return `<div class="live-tactics-board" data-live-tactics-board>${sections.join("")}</div>`;
    }

    // 用户点击「应用此符文」：走既有 POST /api/gameplay/runes/apply 写入通道，绝不自动写入。
    async function apply_tactics_runes(button, data_override = null) {
      const host = get_host();
      const state = host.state;
      const data = data_override || state?.live;
      if (!button || !data || String(data.phase || "") !== "ChampSelect" || typeof host.api !== "function") return false;
      const sig = String(button.dataset?.tacticsApplyRunes || "");
      const tactics = (sig && state?.tacticsCache?.get?.(sig)) || (() => {
        const params = build_tactics_params(data);
        return params ? state?.tacticsCache?.get?.(params.signature) : null;
      })();
      const rp = tactics?.matchup?.runePage;
      const self = find_self(data);
      const cid = Number(rp?.championId || own_champion_id(data, self) || 0);
      const perk_ids = Array.isArray(rp?.selectedPerkIds) ? rp.selectedPerkIds.map(Number).filter((id) => id > 0) : [];
      if (!rp || cid <= 0 || !Number(rp.primaryStyleId) || !Number(rp.subStyleId) || perk_ids.length < 6) {
        host.showToast?.("对位符文数据不完整，暂时不能应用");
        return false;
      }
      const champ_name = String(self?.championName || champion_name(cid)).trim();
      const payload = {
        championName: champ_name,
        source: String(rp.source || rp.sourceLabel || "OPGG"),
        championId: cid,
        primaryStyleId: Number(rp.primaryStyleId),
        subStyleId: Number(rp.subStyleId),
        selectedPerkIds: perk_ids,
      };
      const spells = state?.applyRuneSpells === false ? [] : [Number(rp.spell1Id || 0), Number(rp.spell2Id || 0)].filter((id) => id > 0 && id <= 100000);
      if (spells.length === 2 && spells[0] !== spells[1]) {
        payload.spell1Id = spells[0];
        payload.spell2Id = spells[1];
      }
      button.disabled = true;
      button.textContent = "正在应用…";
      try {
        const res = await host.api(
          "/api/gameplay/runes/apply",
          { method: "POST", body: JSON.stringify(payload) },
          "apply-tactics-runes",
          15000,
        );
        host.showToast?.(
          payload.spell1Id
            ? (res?.spellApplied === true ? "对位符文和召唤师技能已应用" : "对位符文已应用，召唤师技能未能同步")
            : "对位符文已应用并设为当前页",
        );
        button.textContent = "再次应用";
        return true;
      } catch (error) {
        host.showToast?.(error?.message || "对位符文应用失败");
        button.textContent = "应用此符文";
        return false;
      } finally {
        button.disabled = false;
      }
    }

    function bind(scope) {
      if (!scope?.querySelectorAll) return;
      const host = get_host();
      for (const btn of scope.querySelectorAll("[data-tactics-apply-runes]")) {
        if (typeof host.bindLiveNode === "function") {
          host.bindLiveNode(btn, "click", "tactics-apply-runes", () => { void apply_tactics_runes(btn); });
        } else if (!btn._tacticsBound) {
          btn._tacticsBound = true;
          btn.addEventListener("click", () => { void apply_tactics_runes(btn); });
        }
      }
    }

    return Object.freeze({
      render,
      renderTopbarPills: render_topbar_pills,
      draftCoachSignature: draft_coach_signature,
      ensureDraftCoach: ensure_draft_coach,
      ensureTactics: ensure_tactics,
      sync,
      onTabActivate: on_tab_activate,
      applyTacticsRunes: apply_tactics_runes,
      bind,
      reset,
    });
  }

  const default_api = create_instance(null);
  return Object.freeze({
    ...default_api,
    create: create_instance,
  });
});

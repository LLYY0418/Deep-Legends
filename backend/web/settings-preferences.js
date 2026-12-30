(() => {
  "use strict";
  const enumOf = (...values) => ({values});
  const integer = (min,max) => ({min,max});
  const toggle = {enabled:"boolean"};
  const timed = {...toggle,delayMs:integer(0,300000)};
  const pools = Object.fromEntries(["default","top","jungle","middle","bottom","utility"].map(key=>[key,{array:integer(1,10000),maxLength:20}]));
  const side = {...timed,strategy:enumOf("show-only","show-then-lock","lock-now"),lockDelayMs:integer(0,300000),avoidTeammateIntent:"boolean",champions:pools,legacyLaneChampions:pools};
  const group = {ban:side,pick:side,bench:{...toggle,holdMs:integer(0,300000),preferFirst:"boolean",handleTrade:"boolean"}};
  const watchSchema = {
    schemaVersion:integer(1,10),masterEnabled:"boolean",
    rules:{autoAccept:timed,autoReconnect:timed,autoPlayAgain:toggle,autoHonor:{...toggle,strategy:"string"},skipCelebration:toggle,
      positionBroadcast:{...toggle,visibility:"string",teamComposition:"boolean",assignedPosition:"boolean"},promoteLeader:toggle,
      invitations:{...toggle,policies:{map:enumOf("accept","decline","ignore"),keyPattern:/^(?:default|[0-9]{1,5})$/}},
      autoMatchmaking:{...timed,minPartySize:integer(1,5)}},
    facade:{statusMessageEnabled:"boolean",statusMessage:"string",rankEnabled:"boolean",rank:{rankedLeagueQueue:"string",rankedLeagueTier:"string",rankedLeagueDivision:"string"}},
    champSelect:{enabled:"boolean",groups:Object.fromEntries(["ranked","normal","aram","arena","event","practice"].map(key=>[key,group]))},
  };
  const rendererSchema = {
    theme:enumOf("auto","light","dark","azure","emerald","violet","crimson","aurora","oled"),density:enumOf("comfortable","compact"),sidebar:enumOf("expanded","collapsed"),
    "ui-scale":enumOf("auto","0.9","1","1.1","1.25","1.4","1.5","1.75","2"),
    "default-page":enumOf("overview","champions","live","favorites","suite"),"match-count":enumOf("10","20","30","40","50"),
    "default-match-filter":enumOf("all","solo","flex"),"champion-position":enumOf("all","top","jungle","mid","adc","support"),
    "live-order":enumOf("team","position","kda","win-rate"),"live-refresh":enumOf("true","false"),"live-interval":enumOf("3","5","10","15","30","60"),
    "mask-names":enumOf("true","false"),"confirm-replay":enumOf("true","false"),"auto-live":enumOf("true","false"),
    "live-tags":{array:enumOf("self","premade","pro","hidden","autofill","squad","positions"),maxLength:7},
  };
  const autoEntry = {runes:{primaryStyleId:integer(1,100000),subStyleId:integer(1,100000),selectedPerkIds:{array:integer(0,100000),maxLength:9}},spells:{spell1Id:integer(1,100000),spell2Id:integer(1,100000)},items:{boots:{array:integer(1,1000000),maxLength:3},starter:{array:{id:integer(1,1000000),count:integer(1,99)},maxLength:6},core:{array:integer(1,1000000),maxLength:6},situational:{array:integer(1,1000000),maxLength:6}},updatedAt:"string"};
  const autoConfigSchema = {version:integer(1,Number.MAX_SAFE_INTEGER),enabled:"boolean",runes:"boolean",spells:"boolean",items:"boolean",champions:{map:{map:autoEntry,keyPattern:/^(?:ranked(?:-(?:top|jungle|middle|bottom|utility))?|normal|aram|hextech|urf|event)$/,maxKeys:11},keyPattern:/^[1-9][0-9]{0,3}$/,maxKeys:1000}};
  const mayhemAssistSchema = {enabled:"boolean",augmentCards:"boolean",recommendBadge:"boolean",styleFitHint:"boolean",champSelectRoster:"boolean",champSelectPanel:"boolean",liveStyles:"boolean",autoWriteItemSets:"boolean"};
  const summoner_keys_schema = {
    flashSlot: { nullable: integer(0, 1) },
    mode: enumOf("fixed", "pair"),
    pairSlots: { map: integer(0, 1), keyPattern: /^(?:1|3|6|7|11|12|14|21|32|other)$/, maxKeys: 16 },
    pairInitialized: "boolean",
  };
  const schema = {exportDirectory:"string",renderer:rendererSchema,native:{contentProtection:"boolean",closeBehavior:enumOf("exit","tray"),disableHardwareAcceleration:"boolean"},automatic:"boolean",autoDownload:"boolean",blockAutostart:"boolean",network:{mode:enumOf("auto","direct","manual"),url:"string"},watch:watchSchema,autoConfig:autoConfigSchema,summonerKeys:summoner_keys_schema,mayhemAssist:mayhemAssistSchema};
  function sanitize(value, shape = schema) {
    if (shape.nullable) return value === null ? null : sanitize(value,shape.nullable);
    if (shape === "boolean" || shape === "string") {
      if (typeof value !== shape || shape === "string" && value.length > 1024) throw new Error("设置格式无效");
      return value;
    }
    if (shape.values) { if (!shape.values.includes(value)) throw new Error("设置格式无效"); return value; }
    if (shape.min !== undefined) { if (!Number.isInteger(value) || value < shape.min || value > shape.max) throw new Error("设置格式无效"); return value; }
    if (shape.map) {
      if (!value || typeof value !== "object" || Array.isArray(value) || Object.keys(value).length > (shape.maxKeys || 64)) throw new Error("设置格式无效");
      return Object.fromEntries(Object.entries(value).filter(([key])=>shape.keyPattern.test(key)).map(([key,item])=>[key,sanitize(item,shape.map)]));
    }
    if (shape.array) {
      if (!Array.isArray(value) || value.length > shape.maxLength) throw new Error("设置格式无效");
      return value.map(item=>sanitize(item,shape.array));
    }
    if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("设置格式无效");
    const result = {};
    for (const key of Object.keys(shape)) if (Object.hasOwn(value,key)) result[key] = sanitize(value[key],shape[key]);
    if (shape === schema && result.network?.url) {
      const proxy = new URL(result.network.url);
      if (proxy.username || proxy.password) throw new Error("代理地址不能包含用户名或密码");
    }
    return result;
  }
  function exportProxyURL(value) {
    if (!value) return "";
    const proxy = new URL(value);
    if (!proxy.username && !proxy.password) return value;
    proxy.username = ""; proxy.password = "";
    return proxy.href;
  }
  const formatStars = count => Number.isSafeInteger(count) && count >= 0 ? count.toLocaleString("en-US") : "";
  const backup = Object.freeze({sanitize,rendererSchema,formatStars});
  if (typeof module === "object" && module.exports) { module.exports = backup; return; }
  window.deepLegendsSettingsBackup = backup;
  // Persistence can be blocked (including opaque origins). Keep the current
  // session usable without changing any existing storage key.
  const memory = new Map();
  const preferenceStorage = globalThis.deepLegendsPreferenceStorage || {
    getItem(key) { try { const value=localStorage.getItem(key); if(value!==null){memory.set(key,value);return value;} } catch(_) {} return memory.get(key) ?? null; },
    setItem(key,value) { memory.set(key,String(value)); try { localStorage.setItem(key,String(value)); } catch(_) {} },
    removeItem(key) { memory.delete(key); try { localStorage.removeItem(key); } catch(_) {} },
  };
  globalThis.deepLegendsPreferenceStorage = preferenceStorage;
  const get = id=>document.getElementById(id);
  const controls = {
    theme:"setting-theme","ui-scale":"setting-ui-scale","default-page":"setting-default-page","match-count":"setting-match-count","default-match-filter":"setting-default-match-filter",
    "champion-position":"setting-champion-position","live-order":"setting-live-order","live-refresh":"setting-live-refresh","live-interval":"setting-live-interval","mask-names":"setting-mask-names","confirm-replay":"setting-confirm-replay","auto-live":"setting-auto-live",
  };
  async function api(url,body) {
    const response = await fetch(url,{method:body === undefined ? "GET":"POST",headers:{"Accept":"application/json","Content-Type":"application/json"},...(body === undefined ? {}:{body:JSON.stringify(body)})});
    if (!response.ok) throw new Error("设置保存失败");
    return response.json();
  }
  async function putAPI(path,body) {const r=await fetch(path,{method:"PUT",headers:{"Content-Type":"application/json"},body:JSON.stringify(body)});if(!r.ok)throw Error(await r.text());return r.json();}
  function toast(text) {
    const node=get("toast"); node.textContent=text; node.hidden=false;
    clearTimeout(toast.timer); toast.timer=setTimeout(()=>{node.hidden=true;},3200);
  }
  function modal(title,content) {
    const dialog=document.createElement("dialog"); dialog.className="settings-modal";
    const header=document.createElement("header"),heading=document.createElement("h2"),close=document.createElement("button");
    heading.textContent=title; close.textContent="关闭"; close.className="text-button"; close.type="button";
    header.append(heading,close); dialog.append(header,content); document.body.append(dialog);
    close.addEventListener("click",()=>dialog.close()); dialog.addEventListener("close",()=>dialog.remove(),{once:true});
    dialog.showModal();
  }
  window.deepLegendsSettingsModal = modal;
  let initialized=false;
  window.deepLegendsSections.register("settings-preferences",()=>{
    if(initialized)return; initialized=true;
    const measureScrollbar=()=>{const scroll=document.querySelector(".app-scroll");if(scroll)document.documentElement.style.setProperty("--settings-scrollbar",`${scroll.offsetWidth-scroll.clientWidth}px`);};
    measureScrollbar();window.addEventListener("resize",measureScrollbar);
    const dot=document.querySelector(".settings-new-dot"); if(dot)dot.hidden=preferenceStorage.getItem("lol-loot-settings-app-seen")==="true";
    const markAppSeen=()=>{if(!get("settings-panel").hidden && !get("settings-app-panel").hidden){preferenceStorage.setItem("lol-loot-settings-app-seen","true");if(dot)dot.hidden=true;void preferenceStorage.flush?.();}};
    const appPageObserver=new MutationObserver(markAppSeen);for(const node of [get("settings-panel"),get("settings-app-panel")])appPageObserver.observe(node,{attributes:true,attributeFilter:["hidden"]});
    markAppSeen();window.addEventListener("deep-legends:dispose",()=>appPageObserver.disconnect(),{once:true});
    get("settings-github").addEventListener("click",event=>{
      event.preventDefault();
      if(window.desktopPreferences)void window.desktopPreferences.openGithub();
      else window.open("https://github.com/LLYY0418/Deep-Legends","_blank","noopener,noreferrer");
    });
    const showStars = count => {
      const node=get("settings-github-count"),text=formatStars(count);
      node.textContent=text; node.hidden=!text;
    };
    void api("/api/github/stars").then(value=>showStars(value.count)).catch(()=>showStars(null));
    // R345 P5：统一使用项目标准箭头 SVG（与区服选择一致），替代文字字符 ⌄。
    const flash_caret_svg = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" aria-hidden="true"><path d="m6 9 6 6 6-6"/></svg>';
    function create_flash_caret_node() {
      const caret = document.createElement("span");
      caret.className = "ac-flash-caret";
      caret.setAttribute("aria-hidden", "true");
      caret.innerHTML = flash_caret_svg;
      return caret;
    }
    for (const static_caret of document.querySelectorAll("#setting-flash-keys .ac-flash-caret")) {
      static_caret.innerHTML = flash_caret_svg;
    }
    const flash_pair_items = [
      { key: "14", spell_id: 14, label: "闪现 + 点燃" },
      { key: "12", spell_id: 12, label: "闪现 + 传送" },
      { key: "7", spell_id: 7, label: "闪现 + 治疗" },
      { key: "21", spell_id: 21, label: "闪现 + 屏障" },
      { key: "1", spell_id: 1, label: "闪现 + 净化" },
      { key: "3", spell_id: 3, label: "闪现 + 虚弱" },
      { key: "6", spell_id: 6, label: "闪现 + 幽灵疾步" },
      { key: "11", spell_id: 11, label: "闪现 + 惩戒" },
      { key: "32", spell_id: 32, label: "闪现 + 标记（雪球）" },
      { key: "other", spell_id: 0, label: "闪现 + 其他技能" },
    ];
    const flash_pair_key_set = new Set(flash_pair_items.map(item => item.key));
    const spell_icon_paths = new Map();
    let spell_icons_requested = false;
    let flashKeys;
    let pair_panel_open = false;

    function normalize_pair_slots(raw) {
      const out = {};
      if (!raw || typeof raw !== "object" || Array.isArray(raw)) return out;
      for (const [k, v] of Object.entries(raw)) {
        if ((v === 0 || v === 1) && flash_pair_key_set.has(k)) out[k] = v;
      }
      if (!Object.hasOwn(out, "32") && (raw["39"] === 0 || raw["39"] === 1)) out["32"] = raw["39"];
      return out;
    }
    function spell_icon_src(spell_id) {
      const icon_path = spell_icon_paths.get(spell_id);
      if (icon_path) {
        if (icon_path.startsWith("ddragon:")) return `/api/champion-asset?source=ddragon&path=${encodeURIComponent(icon_path.slice(8))}`;
        if (icon_path.startsWith("builtin:")) return `/api/champion-asset?source=builtin&path=${encodeURIComponent(icon_path.slice(8))}`;
        return `/api/image?path=${encodeURIComponent(icon_path)}`;
      }
      return `/api/image?path=${encodeURIComponent(`/lol-game-data/assets/v1/summoner-spells/${spell_id}.png`)}`;
    }
    function ensure_spell_icons() {
      if (spell_icons_requested) return;
      spell_icons_requested = true;
      void fetch("/api/gameplay/summoner-spells", { headers: { Accept: "application/json" } })
        .then(r => (r?.ok ? r.json() : null))
        .then(data => {
          const list = Array.isArray(data?.spells) ? data.spells : [];
          let updated = false;
          for (const item of list) {
            const id = Number(item?.id);
            if (id > 0 && typeof item?.iconPath === "string" && item.iconPath) {
              spell_icon_paths.set(id, item.iconPath);
              updated = true;
            }
          }
          if (updated && flashKeys && pair_panel_open) render_flash_pair_panel(flashKeys);
        })
        .catch(() => {});
    }
    function create_spell_icon_node(spell_id, key, alt) {
      const wrap = document.createElement("span");
      wrap.className = "ac-flash-icon";
      wrap.dataset.spellId = String(key);
      if (spell_id > 0) {
        const img = document.createElement("img");
        img.src = spell_icon_src(spell_id);
        img.alt = alt;
        img.width = 28;
        img.height = 28;
        img.loading = "lazy";
        img.decoding = "async";
        img.addEventListener("error", () => { img.src = "/image-unavailable.svg"; }, { once: true });
        wrap.append(img);
      } else {
        // 「其他技能」使用统一矢量占位图标，继承主题颜色变量
        wrap.setAttribute("aria-hidden", "true");
        wrap.innerHTML = '<svg viewBox="0 0 24 24" aria-hidden="true"><circle cx="6" cy="12" r="1.6"/><circle cx="12" cy="12" r="1.6"/><circle cx="18" cy="12" r="1.6"/></svg>';
      }
      return wrap;
    }
    function ensure_pair_panel(host) {
      let panel = get("setting-flash-pairs");
      if (panel) return panel;
      const card = host.closest(".ac-setting-flash");
      if (!card || !card.parentElement) return null;
      panel = document.createElement("div");
      panel.id = "setting-flash-pairs";
      panel.className = "ac-flash-pairs";
      panel.hidden = true;
      card.insertAdjacentElement("afterend", panel);
      return panel;
    }
    async function save_flash_keys(payload) {
      const saved = await putAPI("/api/settings/summoner-keys", payload);
      renderFlashKeys(saved);
      window.dispatchEvent(new CustomEvent("deep-legends:summoner-keys-changed", { detail: saved }));
      return saved;
    }
    function render_flash_pair_panel(value) {
      const host = get("setting-flash-keys");
      if (!host) return;
      const panel = ensure_pair_panel(host);
      if (!panel) return;
      const is_pair = value?.mode === "pair";
      const show = is_pair && pair_panel_open;
      panel.hidden = !show;
      if (!show) return;
      ensure_spell_icons();
      const keys = Array.isArray(value?.keys) ? value.keys : ["", ""];
      const pair_slots = normalize_pair_slots(value?.pairSlots);
      panel.replaceChildren();
      for (const item of flash_pair_items) {
        const chosen = Object.hasOwn(pair_slots, item.key) ? pair_slots[item.key] : null;
        const row = document.createElement("div");
        row.className = "ac-flash-pair-row";
        row.dataset.pairKey = item.key;

        const icons = document.createElement("div");
        icons.className = "ac-flash-pair-icons";
        const flash_icon = create_spell_icon_node(4, "4", "闪现");
        const partner_icon = create_spell_icon_node(item.spell_id, item.key, item.label);
        // 图标左右顺序严格跟随当前行选择：闪现在槽位 0 排左，在槽位 1 排右
        if (chosen === 1) icons.append(partner_icon, flash_icon);
        else icons.append(flash_icon, partner_icon);

        const meta = document.createElement("div");
        meta.className = "ac-flash-pair-meta";
        const name = document.createElement("span");
        name.className = "ac-flash-pair-name";
        name.textContent = item.label;
        meta.append(name);
        if (chosen === null) {
          const tag = document.createElement("span");
          tag.className = "ac-flash-default-tag";
          tag.textContent = "按推荐";
          meta.append(tag);
        }

        const seg = document.createElement("div");
        seg.className = "ac-flash-seg ac-flash-pair-seg";
        seg.setAttribute("role", "group");
        seg.setAttribute("aria-label", item.label);
        for (let slot = 0; slot < 2; slot++) {
          const btn = document.createElement("button");
          btn.type = "button";
          btn.dataset.pairSlot = String(slot);
          btn.textContent = keys[slot] || "—";
          btn.disabled = !keys[slot];
          const active = chosen === slot;
          btn.className = active ? "is-active" : "";
          btn.setAttribute("aria-pressed", String(active));
          btn.onclick = async () => {
            try {
              const next_pairs = normalize_pair_slots(flashKeys?.pairSlots);
              if (next_pairs[item.key] === slot) delete next_pairs[item.key];
              else next_pairs[item.key] = slot;
              await save_flash_keys({
                flashSlot: flashKeys?.flashSlot ?? null,
                mode: "pair",
                pairSlots: next_pairs,
                pairInitialized: true,
              });
            } catch (e) {
              toast(e.message);
            }
          };
          seg.append(btn);
        }
        row.append(icons, meta, seg);
        panel.append(row);
      }
    }
    function renderFlashKeys(value) {
      const first_load = flashKeys === undefined;
      flashKeys = value;
      const is_pair = value?.mode === "pair";
      if (first_load) pair_panel_open = is_pair;
      else if (!is_pair) pair_panel_open = false;

      const host = get("setting-flash-keys");
      if (!host) return;
      const keys = Array.isArray(value?.keys) ? value.keys : ["", ""];
      host.replaceChildren();
      for (let i = 0; i < 2; i++) {
        const b = document.createElement("button"), kbd = document.createElement("kbd");
        kbd.className = "ac-kbd";
        kbd.textContent = keys[i] || "—";
        b.append(kbd, document.createTextNode(i ? "右侧技能" : "左侧技能"));
        b.type = "button";
        b.disabled = !keys[i];
        const active = !is_pair && value?.flashSlot === i;
        b.className = active ? "is-active" : "";
        b.setAttribute("aria-pressed", String(active));
        b.onclick = async () => {
          try {
            const was_pair = flashKeys?.mode === "pair";
            pair_panel_open = false;
            const next_slot = was_pair ? i : (flashKeys?.flashSlot === i ? null : i);
            const has_pair_meta = flashKeys?.mode !== undefined || flashKeys?.pairSlots !== undefined || flashKeys?.pairInitialized !== undefined;
            const payload = has_pair_meta
              ? {
                  flashSlot: next_slot,
                  mode: "fixed",
                  pairSlots: normalize_pair_slots(flashKeys?.pairSlots),
                  ...(flashKeys?.pairInitialized ? { pairInitialized: true } : {}),
                }
              : { flashSlot: next_slot };
            await save_flash_keys(payload);
          } catch (e) {
            toast(e.message);
          }
        };
        host.append(b);
      }
      const pair_btn = document.createElement("button");
      pair_btn.type = "button";
      pair_btn.dataset.flashMode = "pair";
      pair_btn.className = is_pair ? "is-active" : "";
      pair_btn.setAttribute("aria-pressed", String(is_pair));
      pair_btn.setAttribute("aria-expanded", String(is_pair && pair_panel_open));
      const caret = create_flash_caret_node();
      pair_btn.append(document.createTextNode("按搭配"), caret);
      pair_btn.onclick = async () => {
        if (flashKeys?.mode === "pair") {
          // 已在按搭配模式时，再次点击只折叠/展开面板，不取消选择
          pair_panel_open = !pair_panel_open;
          pair_btn.setAttribute("aria-expanded", String(pair_panel_open));
          render_flash_pair_panel(flashKeys);
          return;
        }
        try {
          const existing = normalize_pair_slots(flashKeys?.pairSlots);
          const first_init = !flashKeys?.pairInitialized && Object.keys(existing).length === 0;
          const inherited_slot = flashKeys?.flashSlot === 0 || flashKeys?.flashSlot === 1 ? flashKeys.flashSlot : null;
          const next_pairs = first_init && inherited_slot !== null
            ? Object.fromEntries(flash_pair_items.map(item => [item.key, inherited_slot]))
            : existing;
          pair_panel_open = true;
          await save_flash_keys({
            flashSlot: flashKeys?.flashSlot ?? null,
            mode: "pair",
            pairSlots: next_pairs,
            pairInitialized: true,
          });
        } catch (e) {
          toast(e.message);
        }
      };
      host.append(pair_btn);
      render_flash_pair_panel(value);
    }
    const refreshFlashKeys=()=>void api("/api/settings/summoner-keys").then(renderFlashKeys).catch(()=>{});
    refreshFlashKeys();window.addEventListener("deep-legends:section",e=>{if(e.detail?.name==="settings")refreshFlashKeys();});
    const nativeKeys={"setting-content-protection":"contentProtection","setting-close-behavior":"closeBehavior","setting-disable-hardware":"disableHardwareAcceleration"};
    const syncNative=value=>{
      for(const [id,key] of Object.entries(nativeKeys)){const node=get(id);if(node.type==="checkbox")node.checked=value[key];else node.value=value[key];}
      get("setting-hardware-restart").hidden=value.disableHardwareAcceleration===value.hardwareAccelerationDisabledAtStartup;
    };
    for(const [id,key] of Object.entries(nativeKeys)){
      const node=get(id);node.disabled=!window.desktopPreferences;
      node.addEventListener("change",async()=>{
        node.disabled=true;
        try{syncNative(await window.desktopPreferences.update({[key]:node.type==="checkbox"?node.checked:node.value}));}
        catch(error){syncNative(await window.desktopPreferences.get());toast(error.message);}
        finally{node.disabled=false;}
      });
    }
    void window.desktopPreferences?.get().then(syncNative).catch(()=>{for(const id of Object.keys(nativeKeys))get(id).disabled=true;});
    const syncUpdate = value => {
      get("setting-auto-update").checked = value.automatic !== false;
      get("setting-auto-download").checked = value.autoDownload !== false;
      get("setting-auto-download").disabled = value.automatic === false;
      get("setting-auto-download-row").classList.toggle("is-disabled", value.automatic === false);
    };
    for (const [id,key] of [["setting-auto-update","automatic"],["setting-auto-download","autoDownload"]]) {
      get(id).addEventListener("change",async()=>{
        const node=get(id);get("setting-auto-update").disabled=true;get("setting-auto-download").disabled=true;
        try { const settings=await api("/api/update/settings"); syncUpdate(await api("/api/update/settings",{...settings,[key]:node.checked})); }
        catch(error) { node.checked=!node.checked; toast(error.message); }
        finally { get("setting-auto-update").disabled=false; get("setting-auto-download").disabled=!get("setting-auto-update").checked; get("setting-auto-download-row").classList.toggle("is-disabled",!get("setting-auto-update").checked); }
      });
    }
    get("setting-block-autostart").addEventListener("change",async()=>{
      const node=get("setting-block-autostart");node.disabled=true;
      try{await api("/api/client-autostart",{block:node.checked});}catch(error){node.checked=!node.checked;toast(error.message);}finally{node.disabled=false;}
    });
    void api("/api/update/settings").then(syncUpdate).catch(()=>{get("setting-auto-update").disabled=true;get("setting-auto-download").disabled=true;});
    void api("/api/client-autostart").then(value=>{get("setting-block-autostart").checked=value.block!==false;}).catch(()=>{get("setting-block-autostart").disabled=true;});
    const spellTimerInput=get("setting-spell-timer"),spellTimerConfirm=get("setting-spell-timer-confirm"),spellTimerRow=get("setting-spell-timer-row"),spellTimerEquipInput=get("setting-spell-timer-equipment"),spellTimerEquipRow=get("setting-spell-timer-equipment-row");
    if(spellTimerInput && spellTimerConfirm){
      let spellTimerBusy=false;
      let spellTimerState={supported:false,enabled:false,equipment:false,state:"unsupported",busy:false};
      const syncSpellTimer=status=>{
        if(status && typeof status==="object")spellTimerState={supported:Boolean(status.supported),enabled:Boolean(status.enabled),equipment:Boolean(status.equipment),state:String(status.state||"unsupported"),busy:Boolean(status.busy)};
        const unsupported=!spellTimerState.supported || spellTimerState.state==="unsupported";
        const busy=spellTimerBusy || spellTimerState.busy;
        spellTimerInput.checked=!unsupported && spellTimerState.enabled;
        spellTimerInput.disabled=unsupported || busy;
        spellTimerConfirm.hidden=unsupported || spellTimerState.state!=="needs-confirm";
        spellTimerConfirm.disabled=busy;
        if(spellTimerRow)spellTimerRow.classList.toggle("is-disabled",unsupported);
        if(spellTimerEquipInput){
          const equipDisabled=unsupported || !spellTimerState.enabled || busy;
          spellTimerEquipInput.checked=!unsupported && spellTimerState.equipment;
          spellTimerEquipInput.disabled=equipDisabled;
          if(spellTimerEquipRow)spellTimerEquipRow.classList.toggle("is-disabled",equipDisabled);
        }
      };
      const spellTimerPost=async(url,body)=>{
        const response=await fetch(url,{method:"POST",headers:{"Accept":"application/json","Content-Type":"application/json"},...(body===undefined?{}:{body:JSON.stringify(body)})});
        let payload={};
        try{payload=await response.json();}catch(_){}
        return {ok:response.ok,payload};
      };
      const refreshSpellTimer=()=>void api("/api/spell-timer/status").then(syncSpellTimer).catch(()=>syncSpellTimer({supported:false,enabled:false,equipment:false,state:"unsupported",busy:false}));
      spellTimerInput.addEventListener("change",async()=>{
        if(spellTimerBusy)return;
        const targetEnabled=spellTimerInput.checked;
        spellTimerBusy=true;syncSpellTimer();
        try{
          const {ok,payload}=await spellTimerPost("/api/spell-timer/enabled",{enabled:targetEnabled});
          spellTimerBusy=false;
          if(payload && typeof payload.state==="string")syncSpellTimer(payload);
          else syncSpellTimer();
          if(payload?.declined){
            spellTimerInput.checked=false;
            return;
          }
          if(!ok){
            toast(payload?.error || "设置保存失败");
          }
        }catch(error){
          spellTimerBusy=false;syncSpellTimer();toast(error.message || "设置保存失败");
        }
      });
      if(spellTimerEquipInput){
        spellTimerEquipInput.addEventListener("change",async()=>{
          if(spellTimerBusy)return;
          const targetEnabled=spellTimerEquipInput.checked;
          spellTimerBusy=true;syncSpellTimer();
          try{
            const {ok,payload}=await spellTimerPost("/api/spell-timer/equipment",{enabled:targetEnabled});
            spellTimerBusy=false;
            if(payload && typeof payload.state==="string")syncSpellTimer(payload);
            else syncSpellTimer();
            if(!ok){
              toast(payload?.error || "设置保存失败");
            }
          }catch(error){
            spellTimerBusy=false;syncSpellTimer();toast(error.message || "设置保存失败");
          }
        });
      }
      spellTimerConfirm.addEventListener("click",async()=>{
        if(spellTimerBusy)return;
        spellTimerBusy=true;syncSpellTimer();
        try{
          const {ok,payload}=await spellTimerPost("/api/spell-timer/confirm");
          spellTimerBusy=false;
          if(payload && typeof payload.state==="string")syncSpellTimer(payload);
          else syncSpellTimer();
          if(!ok && !payload?.declined){
            toast(payload?.error || "操作失败");
          }
        }catch(error){
          spellTimerBusy=false;syncSpellTimer();toast(error.message || "操作失败");
        }
      });
      refreshSpellTimer();
      window.addEventListener("deep-legends:section",e=>{if(e.detail?.name==="settings")refreshSpellTimer();});
    }
    const defaultMayhemAssist = {enabled:true,augmentCards:true,recommendBadge:true,styleFitHint:true,champSelectRoster:true,champSelectPanel:true,liveStyles:true,autoWriteItemSets:false};
    const mayhemAssistSubKeys = new Set(Object.keys(defaultMayhemAssist).filter(key=>key!=="enabled"));
    let fallbackMayhemAssist = {...defaultMayhemAssist};
    const normalizeMayhemAssist = (value,base=defaultMayhemAssist)=>{const out={};for(const key of Object.keys(defaultMayhemAssist))out[key]=typeof value?.[key]==="boolean"?value[key]:Boolean(base[key]);return out;};
    const readMayhemAssist = ()=>window.deepLegendsMayhemAssist ? window.deepLegendsMayhemAssist.get() : {...fallbackMayhemAssist};
    if(typeof window.mayhemAssistEnabled!=="function"){
      const fallbackEnabled = key=>{const current=readMayhemAssist();return current.enabled && mayhemAssistSubKeys.has(key) && current[key]===true;};
      window.mayhemAssistEnabled = fallbackEnabled;
      globalThis.mayhemAssistEnabled = fallbackEnabled;
    }
    const saveMayhemAssist = async patch=>{
      if(window.deepLegendsMayhemAssist?.save)return window.deepLegendsMayhemAssist.save(patch);
      const next = normalizeMayhemAssist(patch,fallbackMayhemAssist);
      const result = await api("/api/ui-preferences",{mode:"update",values:{},mayhemAssist:next});
      fallbackMayhemAssist = result?.mayhemAssist && typeof result.mayhemAssist==="object" ? normalizeMayhemAssist(result.mayhemAssist,next) : next;
      window.dispatchEvent(new CustomEvent("deep-legends:mayhem-assist-changed",{detail:{...fallbackMayhemAssist}}));
      return {...fallbackMayhemAssist};
    };
    const mayhemPanel=get("settings-mayhem-panel"),mayhemMasterRow=get("setting-mayhem-master-row"),mayhemMasterInput=get("setting-mayhem-enabled"),mayhemChildren=get("setting-mayhem-children");
    if(mayhemPanel && mayhemMasterRow && mayhemMasterInput && mayhemChildren){
      const mayhemChildRows=[...mayhemChildren.querySelectorAll("[data-mayhem-assist-row]")];
      const mayhemInputs=[...mayhemPanel.querySelectorAll("input[data-mayhem-assist-key]")];
      let mayhemBusy=false;
      const syncMayhemAssist=value=>{
        const current=normalizeMayhemAssist(value,readMayhemAssist());
        mayhemMasterInput.checked=current.enabled;
        mayhemMasterInput.disabled=mayhemBusy;
        for(const row of mayhemChildRows){
          const key=row.dataset.mayhemAssistRow,parent_key=row.dataset.mayhemAssistParent,input=row.querySelector("input[data-mayhem-assist-key]");
          // 父开关（总开关或直属上级开关）关闭时禁用当前行，保留已存勾选态，重开后恢复可操作。
          const disabled=!current.enabled || (parent_key ? !current[parent_key] : false);
          row.classList.toggle("is-disabled",disabled);
          if(input){input.checked=Boolean(current[key]);input.disabled=mayhemBusy||disabled;}
        }
      };
      // 海斗助手设置始终展开，不提供收起交互，并忽略任何历史收起/隐藏残留状态。
      mayhemChildren.hidden=false;
      syncMayhemAssist(readMayhemAssist());
      for(const input of mayhemInputs){
        input.addEventListener("change",async()=>{
          const key=input.dataset.mayhemAssistKey,previous=readMayhemAssist(),optimistic={...previous,[key]:input.checked};
          mayhemBusy=true;syncMayhemAssist(optimistic);
          try{const saved=await saveMayhemAssist({[key]:input.checked});mayhemBusy=false;syncMayhemAssist(saved);}
          catch(error){mayhemBusy=false;syncMayhemAssist(previous);toast(error.message);}
        });
      }
      const onMayhemChanged=event=>{if(!mayhemBusy)syncMayhemAssist(event.detail||readMayhemAssist());};
      window.addEventListener("deep-legends:mayhem-assist-changed",onMayhemChanged);
      window.addEventListener("deep-legends:dispose",()=>window.removeEventListener("deep-legends:mayhem-assist-changed",onMayhemChanged),{once:true});
    }
    get("setting-release-notes").addEventListener("click",async()=>{
      try{const data=await api("/api/release-notes"),content=document.createElement("pre");content.textContent=data.notes;modal("本版更新内容",content);}catch(error){toast(error.message);}
    });
    for(const kind of ["data","logs"]){const node=get(`setting-open-${kind}`);node.disabled=!window.desktopPreferences;node.addEventListener("click",()=>void window.desktopPreferences.openDirectory(kind));}
    async function createBackup(){
      const renderer={};
      for(const key of Object.keys(rendererSchema)){
        let value=preferenceStorage.getItem(`lol-loot-${key}`);
        if(value===null && controls[key]){const node=get(controls[key]);value=node.type==="checkbox"?String(node.checked):node.value;}
        if(value!==null)renderer[key]=key==="live-tags"?JSON.parse(value):value;
      }
      const [native,update,autostart,network,watch,autoConfig,summonerKeys]=await Promise.all([window.desktopPreferences?.get()||{},api("/api/update/settings"),api("/api/client-autostart"),api("/api/champions/network"),api("/api/watch/rules"),api("/api/auto-config/settings"),api("/api/settings/summoner-keys")]);
      const backup_summoner_keys = {
        flashSlot: summonerKeys.flashSlot ?? null,
        ...(summonerKeys.mode !== undefined ? { mode: summonerKeys.mode } : {}),
        ...(summonerKeys.pairSlots !== undefined ? { pairSlots: normalize_pair_slots(summonerKeys.pairSlots) } : {}),
        ...(typeof summonerKeys.pairInitialized === "boolean" ? { pairInitialized: summonerKeys.pairInitialized } : {}),
      };
      return sanitize({...(window.desktopShare?.getSaveDirectory ? {exportDirectory:(await window.desktopShare.getSaveDirectory()).directory||""}:{}),renderer,native,automatic:update.automatic!==false,autoDownload:update.autoDownload!==false,blockAutostart:autostart.block!==false,network:{mode:network.mode,url:exportProxyURL(network.url||"")},watch,autoConfig,summonerKeys:backup_summoner_keys,...(window.deepLegendsMayhemAssist?.persisted ? {mayhemAssist:window.deepLegendsMayhemAssist.get()} : {})});
    }
    async function applyBackupValues(data, notify=true){
      let count=0;
      if(data.autoConfig){const current=await api("/api/auto-config/settings");await putAPI("/api/auto-config/settings",{...data.autoConfig,version:current.version});count++;}
      if(data.summonerKeys){await save_flash_keys(data.summonerKeys);count++;}
      if(data.mayhemAssist){await saveMayhemAssist(data.mayhemAssist);count++;}

      if(data.watch){
        const merge=(current,patch)=>{const result={...current};for(const [key,value] of Object.entries(patch))result[key]=value&&typeof value==="object"&&!Array.isArray(value)?merge(current?.[key]||{},value):value;return result;};
        const current=sanitize({watch:await api("/api/watch/rules")}).watch;
        await api("/api/watch/rules",merge(current,data.watch));count++;
      }
      if(data.exportDirectory!==undefined && window.desktopShare?.setSaveDirectory){await window.desktopShare.setSaveDirectory(data.exportDirectory);count++;}
      if(data.network){await api("/api/champions/network",data.network);count++;}
      if(data.native && Object.keys(data.native).length && window.desktopPreferences){syncNative(await window.desktopPreferences.update(data.native));count+=Object.keys(data.native).length;}
      if(data.automatic!==undefined || data.autoDownload!==undefined){const settings=await api("/api/update/settings");syncUpdate(await api("/api/update/settings",{...settings,...(data.automatic===undefined?{}:{automatic:data.automatic}),...(data.autoDownload===undefined?{}:{autoDownload:data.autoDownload})}));count++;}
      if(data.blockAutostart!==undefined){await api("/api/client-autostart",{block:data.blockAutostart});get("setting-block-autostart").checked=data.blockAutostart;count++;}
      for(const [key,value] of Object.entries(data.renderer||{})){
        if(key==="density"||key==="sidebar"){
          const defaults=key==="density"?"comfortable":"expanded";
          if((preferenceStorage.getItem(`lol-loot-${key}`)||defaults)!==value)get(key==="density"?"density-toggle":"settings-sidebar-toggle").click();
        }else{
          preferenceStorage.setItem(`lol-loot-${key}`,key==="live-tags"?JSON.stringify(value):value);
          const node=controls[key] ? get(controls[key]) : null;if(node){if(node.type==="checkbox")node.checked=value==="true";else node.value=value;node.dispatchEvent(new Event("change",{bubbles:true}));}
        }
        count++;
      }
      window.dispatchEvent(new CustomEvent("deep-legends:settings-imported"));
      if(notify)toast(`已导入 ${count} 项`);
      return count;
    }
    async function applyBackup(raw){
      const data=sanitize(raw); // Validate every recognized field before any write.
      const previous=await createBackup();
      try { return await applyBackupValues(data); }
      catch(error) {
        try { await applyBackupValues(previous,false); }
        catch(rollbackError) { error.cause=rollbackError; }
        throw error;
      }
    }
    get("setting-backup-export").addEventListener("click",async()=>{
      try{const data=await createBackup(),url=URL.createObjectURL(new Blob([JSON.stringify(data,null,2)],{type:"application/json"})),link=document.createElement("a");link.href=url;link.download="deep-legends-settings.json";link.click();setTimeout(()=>URL.revokeObjectURL(url),1000);}catch(error){toast(error.message);}
    });
    get("setting-backup-import").addEventListener("click",()=>get("setting-backup-file").click());
    get("setting-backup-file").addEventListener("change",async event=>{
      try{const file=event.target.files[0];if(!file)return;if(file.size>2*1024*1024)throw new Error("设置格式无效");await applyBackup(JSON.parse(await file.text()));}catch(error){toast(error.message);}finally{event.target.value="";}
    });
    window.deepLegendsSettingsBackup = Object.freeze({...backup,createBackup,applyBackup});
  });
})();

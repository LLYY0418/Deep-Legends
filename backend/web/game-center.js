(()=>{
"use strict";
// 本机无隐私偏好键（符合 ui-preferences.js 白名单，JSON < 300B）
const PREFS_KEY="lol-loot-game-center-v1",PAUSE_MSG="检测到正在对局，训练已自动暂停并释放内存";
const MATCH_PHASES=new Set(["ChampSelect","GameStart","InProgress","Reconnect"]);
// 竞技场物理常量（逻辑尺寸 <= 840x460，48 槽环形粒子池零帧内 GC）
const W=840,H=440,PAD=34,PR=22,BR=27,SPD=210,FD=165,MIN_C=20,IMP_R=75,FOG_X=565,NEXT_MS=1100,POOL_N=48;
const DIFFS=[["warmup","匹配热身",295,325],["ranked","排位实战",210,245],["challenger","王者极限",155,195]];
const DIFF_MAP=Object.fromEntries(DIFFS.map(([k,lb,lo,hi])=>[k,{lb,lo,hi}]));
const METRICS=[["streak","当前连躲"," gc-metric-focus"],["last","本次反应 (ms)",""],["best","最快反应 (ms)",""],["avg","近 10 次平均 (ms)",""],["rate","本轮躲避率",""]];
const {cos,sin,hypot,random:rnd,round,floor,max,min,atan2,PI}=Math,TAU=PI*2;
const registry=new Map();
let panel=null,view="lobby",active_id=null,active_game=null,notice="",synced=false,manual_key=false,disposed=false,bound=false,saved=false;

const $=(r,q)=>r.querySelector(q),$$=(r,q)=>r.querySelectorAll(q),now_ms=()=>performance.now();
const store=()=>globalThis.deepLegendsPreferenceStorage||globalThis.localStorage||null;
const clamp=(v,lo,hi)=>v<lo?lo:v>hi?hi:v;
const esc=v=>String(v??"").replace(/[&<>"']/g,c=>({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;"}[c]));
const rate_s=(d,a)=>a?`${round(d/a*100)}%`:"—";
const grade_s=ms=>ms<175?"王者神反应":ms<205?"宗师级":ms<240?"钻石级":ms<285?"黄金级":"极限擦边";
const is_field=el=>(el instanceof Element&&/^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName))||Boolean(el?.isContentEditable);
const set_on=(el,v)=>el?.setAttribute("aria-pressed",String(Boolean(v)));
const btn=(c,a,t)=>`<button type="button"${c?` class="${c}"`:""} ${a}>${t}</button>`;
const def_prefs=()=>({flashKey:"F",soundOn:true,strictKey:false,fogMode:false,difficulty:"ranked",malphite:{bestMs:null,bestStreak:0,attempts:0,dodges:0}});

function norm_prefs(r){
  const p=def_prefs();if(!r||typeof r!=="object")return p;
  if(r.flashKey==="D"||r.flashKey==="F")p.flashKey=r.flashKey;
  for(const k of["soundOn","strictKey","fogMode"])if(typeof r[k]==="boolean")p[k]=r[k];
  if(Object.hasOwn(DIFF_MAP,r.difficulty))p.difficulty=r.difficulty;
  const m=r.malphite;
  if(m&&typeof m==="object"){
    if(Number.isFinite(m.bestMs)&&m.bestMs>0)p.malphite.bestMs=round(m.bestMs);
    for(const k of["bestStreak","attempts","dodges"])if(Number.isFinite(m[k])&&m[k]>=0)p.malphite[k]=floor(m[k]);
  }
  return p;
}
let prefs=(()=>{try{const t=store()?.getItem(PREFS_KEY);if(!t)return def_prefs();saved=true;return norm_prefs(JSON.parse(t));}catch(_){return def_prefs();}})();
const save_prefs=()=>{try{store()?.setItem(PREFS_KEY,JSON.stringify(prefs));saved=true;}catch(_){}};
const get_panel=el=>(panel=el||panel||document.getElementById("game-center-panel"));

// 首次打开只读同步客户端闪现键位，不反写设置
async function sync_keys_once(){
  if(synced||saved||manual_key||typeof fetch!=="function")return;
  synced=true;
  try{
    const r=await fetch("/api/settings/summoner-keys",{credentials:"same-origin",cache:"no-store"});
    if(!r?.ok)return;
    const d=await r.json();if(manual_key)return;
    const k=d?.flashSlot===0?"D":"F";
    if(prefs.flashKey!==k){prefs.flashKey=k;sync_bar();active_game?.sync?.();}
  }catch(_){}
}
// 确定性销毁运行中的小游戏，彻底释放画布、RAF、定时器、音频和全局事件
function destroy_active_game(){const g=active_game;active_game=null;active_id=null;if(g)try{g.destroy();}catch(_){}}
function sync_bar(){
  if(!panel)return;
  for(const b of $$(panel,"[data-gc-key]"))set_on(b,b.dataset.gcKey===prefs.flashKey);
  const sb=$(panel,"[data-gc-sound]");if(sb){set_on(sb,prefs.soundOn);sb.textContent=`音效：${prefs.soundOn?"开":"关"}`;}
}
function shell(body){
  const ks=["D","F"].map(k=>btn("",`data-gc-key="${k}" aria-pressed="${prefs.flashKey===k}"`,k)).join("");
  const bn=notice?`<div class="gc-banner" role="status" aria-live="polite">${esc(notice)}</div>`:"";
  return `<header class="gc-toolbar"><div class="gc-title-group"><h1 id="game-center-title">游戏中心</h1><p class="gc-muted">排队等局时的轻量微操训练 · 进入英雄选择自动释放资源</p></div><div class="gc-group"><div class="gc-key-group" role="group" aria-label="闪现键位"><span>闪现键位</span><span class="gc-seg">${ks}</span></div>${btn("gc-chip",`data-gc-sound aria-pressed="${prefs.soundOn}"`,`音效：${prefs.soundOn?"开":"关"}`)}${btn("gc-btn","data-gc-back","← 返回")}</div></header>${bn}${body}`;
}
// 大厅卡片视图：零 Canvas、零 AudioContext、零 RAF、零全局键盘监听
function render_lobby(container){
  const p=get_panel(container);if(!p)return;
  destroy_active_game();view="lobby";p.classList.add("game-center-page");
  const cards=[...registry.values()].map(g=>`<article class="gc-card" data-gc-card="${esc(g.id)}"><div class="gc-row"><h2>${esc(g.title)}</h2><span class="gc-badge">${esc(g.category)}</span></div><p>${esc(g.summary)}</p><div class="gc-card-stats" data-gc-stats="${esc(g.id)}">${esc(g.getStatsSummary?.(prefs)||"尚未挑战")}</div><div class="gc-row"><span class="gc-muted">${esc(g.controlsHint||"")}</span>${btn("gc-btn gc-btn-primary",`data-gc-start="${esc(g.id)}"`,"开始训练")}</div></article>`).join("");
  p.innerHTML=shell(`<div class="game-center-grid">${cards}</div>`);bind_panel(p);
}
function open_game(id,container){
  const spec=registry.get(id),p=get_panel(container);if(!spec||!p)return;
  destroy_active_game();notice="";view="game";active_id=id;p.classList.add("game-center-page");
  p.innerHTML=shell('<div class="gc-stage-wrap" data-gc-host></div>');bind_panel(p);void sync_keys_once();
  active_game=spec.mount($(p,"[data-gc-host]"),{get_prefs:()=>prefs,save_prefs,open_lobby:()=>render_lobby(p)});
}
function bind_panel(p){
  if(p._gc)return;p._gc=true;
  p.addEventListener("click",e=>{
    const t=e.target instanceof Element?e.target:null;if(!t)return;
    const kb=t.closest("[data-gc-key]");
    if(kb&&(kb.dataset.gcKey==="D"||kb.dataset.gcKey==="F")){manual_key=true;prefs.flashKey=kb.dataset.gcKey;save_prefs();sync_bar();active_game?.sync?.();return;}
    if(t.closest("[data-gc-sound]")){prefs.soundOn=!prefs.soundOn;save_prefs();sync_bar();active_game?.sync?.();return;}
    if(t.closest("[data-gc-back]")){destroy_active_game();const b=document.getElementById("game-center-button");b?b.click():window.dispatchEvent(new CustomEvent("deep-legends:navigate",{detail:{section:"overview"}}));return;}
    const st=t.closest("[data-gc-start]");if(st)open_game(st.dataset.gcStart,p);
  });
}
function register_mini_game(spec){
  if(!spec||typeof spec.id!=="string"||typeof spec.mount!=="function")throw new Error("invalid mini-game spec");
  registry.set(spec.id,spec);if(panel&&view==="lobby"&&!panel.hidden)render_lobby(panel);
}

// 动态主题色板（零硬编码 hex）与 Web Audio / Canvas 图元
function palette(){
  const rt=document.documentElement,cs=typeof getComputedStyle==="function"?getComputedStyle(rt):null;
  const v=(k,fb)=>cs?.getPropertyValue(k)?.trim()||fb;
  const lt=rt?.dataset?.theme==="light"||(cs?.colorScheme?.includes("light")&&!cs.colorScheme.includes("dark"));
  const s=lt?["rgb(232 238 245)","rgb(218 227 237)","rgba(28,48,72,0.09)","rgba(42,138,178,0.14)","rgba(18,118,102,0.24)","rgba(22,148,128,0.56)"]
    :["rgb(11 18 28)","rgb(17 26 39)","rgba(180,152,92,0.08)","rgba(56,178,214,0.11)","rgba(18,112,98,0.34)","rgba(72,212,184,0.52)"];
  return{bg0:s[0],bg1:s[1],grid:s[2],river:s[3],fog0:s[4],fog1:s[5],pri:v("--primary","rgb(217 164 65)"),gold:v("--primary-strong","rgb(240 190 92)"),ok:v("--success","rgb(76 175 125)"),bad:v("--danger","rgb(224 92 92)")};
}
function ramp(param,v0,v1,t,d){param?.setValueAtTime?.(v0,t);if(v1!==v0)param?.exponentialRampToValueAtTime?.(v1,t+d);}
function tone(ctx,type,f0,f1,dur,amp,lp0,lp1){
  const t=ctx.currentTime||0,osc=ctx.createOscillator(),g=ctx.createGain(),flt=lp0?ctx.createBiquadFilter?.():null;
  osc.type=type;ramp(osc.frequency,f0,f1,t,dur);ramp(g.gain,amp,0.001,t,dur+0.01);
  if(flt){flt.type="lowpass";ramp(flt.frequency,lp0,lp1,t,dur);osc.connect(flt);flt.connect(g);}else osc.connect(g);
  g.connect(ctx.destination);osc.start?.(t);osc.stop?.(t+dur+0.02);
}
function arc(c,x,y,r,fill,stroke,lw){c.beginPath();c.arc(x,y,r,0,TAU);if(fill){c.fillStyle=fill;c.fill();}if(stroke){c.strokeStyle=stroke;c.lineWidth=lw||1.5;c.stroke();}}
function seg(c,x1,y1,x2,y2,stroke,lw){c.beginPath();c.moveTo(x1,y1);c.lineTo(x2,y2);c.strokeStyle=stroke;c.lineWidth=lw;c.stroke();}
function poly(c,pts,ox,oy,fill){c.beginPath();for(let i=0;i<pts.length;i+=2)c[i?"lineTo":"moveTo"](ox+pts[i],oy+pts[i+1]);c.closePath();c.fillStyle=fill;c.fill();}
function token(c,x,y,r,fill,ring,img,ch,ang){
  c.save();c.translate(x,y);arc(c,0,0,r+4,null,ring,2);arc(c,0,0,r,fill);
  if(img?.complete&&img.naturalWidth>0){c.save();c.beginPath();c.arc(0,0,r-2.5,0,TAU);c.clip();c.drawImage(img,2.5-r,2.5-r,(r-2.5)*2,(r-2.5)*2);c.restore();}
  else{c.beginPath();for(let i=0;i<6;i+=1){const a=PI/3*i-PI/6;c[i?"lineTo":"moveTo"](cos(a)*r*0.62,sin(a)*r*0.62);}c.closePath();c.strokeStyle=ring;c.lineWidth=1.6;c.stroke();c.fillStyle=ring;c.font="700 13px sans-serif";c.textAlign="center";c.textBaseline="middle";c.fillText(ch,0,1);}
  c.rotate(ang);poly(c,[r+10,0,r+3,-5,r+3,5],0,0,ring);c.restore();
}
function load_icon(id){
  if(typeof Image!=="function")return null;
  try{const i=new Image();i.decoding="async";i.src=`/api/champion-asset?source=communitydragon&path=${encodeURIComponent(`/latest/plugins/rcp-be-lol-game-data/global/default/v1/champion-icons/${id}.png`)}`;return i;}catch(_){return null;}
}

// 势不可挡 · 闪现躲石头人大招（Canvas 2D + Web Audio 合成）
function mount_malphite(host,ctx){
  const get_p=ctx.get_prefs,save_p=ctx.save_prefs,offs=[];
  const bind=(el,ev,fn)=>{el.addEventListener(ev,fn);offs.push(()=>el.removeEventListener(ev,fn));};
  let dead=false,raf=0,ct=0,nt=0,audio=null,noise=null,ts=0,phase="idle",paused=false,streak=0,last_ms=null,res="idle",att=0,dod=0;
  let cast_at=0,imp_at=0,fms=0,ix=0,iy=0,sx=640,sy=220,cd_t=0,knock_t=0,seed=0;
  let px=250,py=220,pa=0,bx=640,by=220,hx=640,hy=220,mx=420,my=220,m_in=false;
  let wk_on=false,wk_x=250,wk_y=220,mk_on=false,mk_x=0,mk_y=0,mk_t=0,gh_on=false,gh_x=0,gh_y=0,gh_tx=0,gh_ty=0,gh_t=0,p_idx=0;
  let ime=load_icon(222),iboss=load_icon(54);
  const rec=[],pool=Array.from({length:POOL_N},()=>({on:false,x:0,y:0,vx:0,vy:0,life:0,max:1,sz:3,k:0}));
  const add_pt=(x,y,vx,vy,lf,sz,k)=>{const o=pool[p_idx];p_idx=(p_idx+1)%POOL_N;o.on=true;o.x=x;o.y=y;o.vx=vx;o.vy=vy;o.life=lf;o.max=lf;o.sz=sz;o.k=k;};
  const burst=(x,y,n,v0,v1,lf,sz,k)=>{for(let i=0;i<n;i+=1){const a=TAU*i/n+(rnd()-0.5)*0.45,sp=v0+rnd()*(v1-v0);add_pt(x,y,cos(a)*sp,sin(a)*sp,lf,sz,k);}};

  function ensure_audio(){
    if(dead||!get_p().soundOn)return null;
    if(!audio){const C=window.AudioContext||window.webkitAudioContext;if(!C)return null;try{audio=new C();}catch(_){return null;}}
    if(audio?.state==="suspended")try{audio.resume?.();}catch(_){}
    return audio;
  }
  function sfx(k){
    const a=ensure_audio();if(!a)return;
    try{
      if(k==="ult"){
        tone(a,"sawtooth",155,42,0.24,0.22,540,140);
        if(a.createBuffer&&a.createBufferSource){
          const sr=a.sampleRate||22050;
          if(!noise){const n=max(1,floor(sr*0.14));noise=a.createBuffer(1,n,sr);const d=noise.getChannelData(0);for(let i=0;i<n;i+=1)d[i]=(rnd()*2-1)*(1-i/n);}
          const src=a.createBufferSource(),g=a.createGain(),t=a.currentTime||0;
          src.buffer=noise;ramp(g.gain,0.14,0.001,t,0.14);src.connect(g);g.connect(a.destination);src.start?.(t);
        }
      }else if(k==="flash"){tone(a,"triangle",780,1520,0.15,0.16);tone(a,"sine",1160,2180,0.15,0.1);}
      else if(k==="hit")tone(a,"sine",112,34,0.28,0.28);
      else tone(a,"square",210,210,0.08,0.07);
    }catch(_){}
  }

  const pi=get_p();
  host.innerHTML=`<div class="gc-stage-bar">${btn("gc-btn","data-gc-lobby","← 返回大厅")}<div class="gc-group"><div class="gc-seg" role="group" aria-label="难度档位">${DIFFS.map(([k,lb])=>btn("",`data-gc-diff="${k}" aria-pressed="${pi.difficulty===k}"`,lb)).join("")}</div>${btn("gc-chip",`data-gc-fog aria-pressed="${pi.fogMode}"`,"草丛迷雾")}${btn("gc-chip",`data-gc-strict aria-pressed="${pi.strictKey}"`,"严格键位")}${btn("gc-btn","data-gc-reset","重置战绩")}</div></div><dl class="gc-metrics">${METRICS.map(([k,lb,c])=>`<div class="gc-metric${c}"><dt>${lb}</dt><dd data-gc-m="${k}">${k==="streak"?"0":"—"}</dd></div>`).join("")}</dl><div class="gc-arena-shell"><canvas class="gc-canvas" width="${W}" height="${H}" aria-label="势不可挡闪现训练竞技场"></canvas><div class="gc-arena-overlay" data-gc-ov hidden><div class="gc-overlay-card"><strong data-gc-ov-t>训练已暂停</strong><p data-gc-ov-p>点击画布或按 Enter 继续训练。</p>${btn("gc-btn gc-btn-primary","data-gc-resume","继续训练 / Enter")}</div></div><div class="gc-feedback-bar"><span class="gc-feedback" data-gc-fb data-tone="idle" role="status" aria-live="polite">保持走位，紧盯墨菲特起手动作…</span><span class="gc-muted" data-gc-hints></span></div></div>`;

  const canvas=$(host,".gc-canvas"),c2d=canvas.getContext?.("2d")||null,ov=$(host,"[data-gc-ov]"),ov_t=$(host,"[data-gc-ov-t]"),ov_p=$(host,"[data-gc-ov-p]"),fb=$(host,"[data-gc-fb]"),hints=$(host,"[data-gc-hints]");
  const mel=Object.fromEntries(METRICS.map(([k])=>[k,$(host,`[data-gc-m="${k}"]`)]));
  const dpr=min(window.devicePixelRatio||1,2);canvas.width=round(W*dpr);canvas.height=round(H*dpr);

  const set_fb=(t,tn="idle")=>{fb.textContent=t;fb.dataset.tone=tn;};
  const avg_ms=()=>rec.length?round(rec.reduce((a,b)=>a+b,0)/rec.length):null;
  const clr=()=>{if(ct){clearTimeout(ct);ct=0;}if(nt){clearTimeout(nt);nt=0;}};
  const stop_raf=()=>{if(raf){window.cancelAnimationFrame(raf);raf=0;}};
  const sched=()=>{clr();nt=setTimeout(()=>{nt=0;if(!dead&&!paused)start_round();},NEXT_MS);};
  const sync_m=()=>{const m=get_p().malphite,av=avg_ms();mel.streak.textContent=String(streak);mel.last.textContent=last_ms==null?"—":`${last_ms} ms`;mel.best.textContent=m.bestMs==null?"—":`${m.bestMs} ms`;mel.avg.textContent=av==null?"—":`${av} ms`;mel.rate.textContent=rate_s(dod,att);};
  const sync_ctl=()=>{const p=get_p();for(const b of $$(host,"[data-gc-diff]"))set_on(b,b.dataset.gcDiff===p.difficulty);set_on($(host,"[data-gc-fog]"),p.fogMode);set_on($(host,"[data-gc-strict]"),p.strictKey);hints.textContent=p.strictKey?`右键走位 · 仅 ${p.flashKey} 键闪现（严格） · Enter 继续`:`右键走位 · ${p.flashKey} / 另一召唤师键 / Space / 侧键闪现`;};

  function draw(now){
    if(!c2d)return;
    const c=c2d,pal=palette(),p=get_p(),fog=p.fogMode;
    c.save();c.scale(dpr,dpr);
    const g=c.createLinearGradient(0,0,W,H);g.addColorStop(0,pal.bg0);g.addColorStop(1,pal.bg1);
    c.fillStyle=g;c.fillRect(0,0,W,H);
    poly(c,[310,0,490,0,350,H,170,H],0,0,pal.river);
    c.beginPath();for(let x=40;x<W;x+=40){c.moveTo(x,0);c.lineTo(x,H);}for(let y=40;y<H;y+=40){c.moveTo(0,y);c.lineTo(W,y);}
    c.strokeStyle=pal.grid;c.lineWidth=1;c.stroke();
    if(fog){c.fillStyle=pal.fog0;c.fillRect(FOG_X,32,W-FOG_X-24,H-64);c.strokeStyle=pal.fog1;c.lineWidth=2;c.setLineDash([8,6]);c.strokeRect(FOG_X,32,W-FOG_X-24,H-64);c.setLineDash([]);c.fillStyle=pal.fog1;c.font="600 12px sans-serif";c.fillText("迷雾草丛 · 无视野区",FOG_X+14,54);}
    if(mk_on){const age=(now-mk_t)/420;if(age>=1)mk_on=false;else{const off=14*(1-age)+3;c.globalAlpha=1-age;for(let i=0;i<4;i+=1){const a=PI/2*i;seg(c,mk_x+cos(a)*(off+6),mk_y+sin(a)*(off+6),mk_x+cos(a)*off,mk_y+sin(a)*off,pal.ok,2);}c.globalAlpha=1;}}
    const vis=!fog||bx<=FOG_X||phase==="resolved";
    if((phase==="casting"&&vis)||(phase==="resolved"&&res!=="early_flash"&&now-cast_at<950)){
      const pr=clamp((now-cast_at)/max(1,fms),0,1);
      arc(c,ix,iy,IMP_R,"rgba(224,72,62,0.16)",pal.bad,2.4);arc(c,ix,iy,max(6,IMP_R*pr),null,"rgba(255,138,76,0.72)",2);
      for(let i=0;i<6;i+=1){const a=PI/3*i+0.3;seg(c,ix+cos(a)*14,iy+sin(a)*14,ix+cos(a)*(IMP_R-6),iy+sin(a)*(IMP_R-6),"rgba(255,108,68,0.45)",1.4);}
    }
    if(m_in&&(phase==="waiting"||phase==="casting")){
      const dx=mx-px,dy=my-py,d=hypot(dx,dy);
      if(d>=MIN_C){const fd=min(d,FD),tx=clamp(px+dx/d*fd,PAD,W-PAD),ty=clamp(py+dy/d*fd,PAD,H-PAD);c.setLineDash([5,6]);seg(c,px,py,tx,ty,"rgba(240,190,92,0.42)",1.5);c.setLineDash([]);arc(c,tx,ty,7,null,"rgba(240,190,92,0.65)",1.5);}
    }
    if(gh_on){const age=(now-gh_t)/480;if(age>=1)gh_on=false;else{c.globalAlpha=(1-age)*0.72;seg(c,gh_x,gh_y,gh_tx,gh_ty,pal.gold,3*(1-age)+1);arc(c,gh_x,gh_y,PR*(1-age*0.2),null,pal.gold,2);arc(c,gh_tx,gh_ty,PR+age*26,null,pal.gold,2);c.globalAlpha=1;}}
    const kl=max(0,knock_t-now),lift=kl>0?sin(kl/700*PI)*26:0,shk=kl>0?sin(now*0.08)*3.5:0;
    if(lift>0){c.beginPath();c.ellipse(px,py+PR*0.75,PR*0.75,7,0,0,TAU);c.fillStyle="rgba(0,0,0,0.34)";c.fill();}
    token(c,px+shk,py-lift,PR,"rgb(22 52 72)",pal.gold,ime,"己",pa);
    if(vis){if(phase==="casting")arc(c,bx,by,BR+10,"rgba(232,74,48,0.28)");token(c,bx,by,BR,"rgb(68 24 22)",pal.bad,iboss,"石",atan2((phase==="casting"?iy:py)-by,(phase==="casting"?ix:px)-bx));}
    for(let i=0;i<POOL_N;i+=1){const o=pool[i];if(!o.on)continue;c.globalAlpha=clamp(o.life/o.max,0,1);arc(c,o.x,o.y,o.sz,o.k?pal.gold:pal.bad);}
    c.globalAlpha=1;
    // 右下角闪现技能图标、冷却转盘与键位角标
    const x0=W-64,y0=H-64,hs=46;
    c.fillStyle="rgba(14,20,30,0.86)";c.strokeStyle=pal.pri;c.lineWidth=2;c.fillRect(x0,y0,hs,hs);c.strokeRect(x0,y0,hs,hs);
    poly(c,[26,8,14,25,23,25,19,38,33,21,24,21],x0,y0,pal.gold);
    if(now<cd_t){c.fillStyle="rgba(8,12,18,0.68)";c.beginPath();c.moveTo(x0+23,y0+23);c.arc(x0+23,y0+23,33,-PI/2,-PI/2+TAU*clamp((cd_t-now)/NEXT_MS,0,1));c.closePath();c.fill();}
    c.fillStyle=pal.gold;c.font="700 12px sans-serif";c.textAlign="right";c.textBaseline="bottom";c.fillText(p.flashKey,x0+hs-4,y0+hs-2);
    c.restore();
  }

  function launch_ult(){
    if(dead||paused||phase!=="waiting")return;
    const now=now_ms(),d=DIFF_MAP[get_p().difficulty]||DIFF_MAP.ranked;
    fms=d.lo+rnd()*(d.hi-d.lo);cast_at=now;imp_at=now+fms;ix=px;iy=py;
    if(get_p().fogMode&&bx>FOG_X+38)bx=FOG_X+34;
    sx=bx;sy=by;phase="casting";sfx("ult");burst(sx,sy,12,60,170,0.36,4.5,0);set_fb("墨菲特施放势不可挡！立即闪现！","warning");
  }
  function start_round(){
    if(dead)return;
    clr();paused=false;ov.hidden=true;ensure_audio();
    px=240+(rnd()-0.5)*60;py=220+(rnd()-0.5)*90;pa=0;wk_on=false;
    const fog=get_p().fogMode;hx=fog?655+rnd()*55:595+rnd()*90;hy=140+rnd()*160;bx=hx;by=hy;
    seed=rnd()*TAU;knock_t=0;phase="waiting";res="waiting";
    set_fb(fog?"草丛视野受限，保持走位随时防开团…":"保持走位，紧盯墨菲特起手动作…","idle");
    ct=setTimeout(()=>{ct=0;launch_ult();},950+rnd()*3550);
    if(!raf){ts=now_ms();raf=window.requestAnimationFrame(tick);}
  }
  function on_hit(now){
    phase="resolved";res="hit";last_ms=null;streak=0;att+=1;get_p().malphite.attempts+=1;save_p();
    bx=ix;by=iy;knock_t=now+700;sfx("hit");burst(ix,iy,18,80,230,0.48,5,0);
    set_fb(`被势不可挡击飞！（窗口 ${round(fms)} ms）`,"danger");sync_m();sched();
  }
  function do_flash(){
    if(dead||paused||(phase!=="waiting"&&phase!=="casting"))return;
    const now=now_ms();if(phase==="casting"&&now>=imp_at){on_hit(now);return;}
    const ox=px,oy=py,dx=mx-ox,dy=my-oy,dist=hypot(dx,dy);
    let nx,ny;
    if(m_in&&dist>=MIN_C){const fd=min(dist,FD);nx=clamp(ox+dx/dist*fd,PAD,W-PAD);ny=clamp(oy+dy/dist*fd,PAD,H-PAD);pa=atan2(dy,dx);}
    else if(m_in&&phase==="casting"&&hypot(mx-ix,my-iy)<=IMP_R){nx=clamp(mx,PAD,W-PAD);ny=clamp(my,PAD,H-PAD);}
    else{nx=clamp(ox+cos(pa)*FD,PAD,W-PAD);ny=clamp(oy+sin(pa)*FD,PAD,H-PAD);}
    px=nx;py=ny;wk_on=false;cd_t=now+NEXT_MS;gh_on=true;gh_x=ox;gh_y=oy;gh_tx=nx;gh_ty=ny;gh_t=now;
    sfx("flash");burst(ox,oy,14,55,160,0.42,4.5,1);burst(nx,ny,10,40,120,0.34,3.8,1);
    const m=get_p().malphite;
    if(phase==="waiting"){clr();phase="resolved";res="early_flash";last_ms=null;streak=0;att+=1;m.attempts+=1;save_p();set_fb("空闪！墨菲特尚未开大，闪现已交掉","warning");sync_m();sched();return;}
    const ms=max(1,round(now-cast_at)),out=hypot(px-ix,py-iy)>IMP_R;
    last_ms=ms;phase="resolved";att+=1;m.attempts+=1;
    if(out){res="dodge";streak+=1;dod+=1;m.dodges+=1;rec.push(ms);if(rec.length>10)rec.shift();if(m.bestMs===null||ms<m.bestMs)m.bestMs=ms;if(streak>m.bestStreak)m.bestStreak=streak;save_p();set_fb(`完美躲开！反应 ${ms} ms · ${grade_s(ms)}`,"success");}
    else{res="bad_direction";streak=0;knock_t=now+680;save_p();sfx("hit");set_fb(`撞进落点！反应 ${ms} ms，但鼠标未拉出击飞圈`,"danger");}
    sync_m();sched();
  }
  function pause(title){
    if(dead||paused)return;
    paused=true;stop_raf();clr();try{audio?.suspend?.();}catch(_){}
    ov_t.textContent=title;ov_p.textContent="窗口切换至后台时已自动暂停渲染与计时，点击画布或按 Enter 继续。";ov.hidden=false;set_fb("已暂停，点击画布或按 Enter 继续","idle");
  }
  function pt(e){const r=canvas.getBoundingClientRect();return r?.width&&r.height?{x:clamp((e.clientX-r.left)/r.width*W,0,W),y:clamp((e.clientY-r.top)/r.height*H,0,H)}:{x:clamp(Number(e.offsetX??e.clientX??W/2),0,W),y:clamp(Number(e.offsetY??e.clientY??H/2),0,H)};}

  function tick(now){
    raf=0;if(dead||paused)return;
    const dt=ts?min(0.05,max(0,(now-ts)/1000)):0.016;ts=now;
    if(wk_on&&now>=knock_t){const dx=wk_x-px,dy=wk_y-py,d=hypot(dx,dy),mv=SPD*dt;if(d<=mv||d<1){px=wk_x;py=wk_y;wk_on=false;}else{px=clamp(px+dx/d*mv,PAD,W-PAD);py=clamp(py+dy/d*mv,PAD,H-PAD);pa=atan2(dy,dx);}}
    if(phase==="waiting"){const t=now*0.0022+seed,fog=get_p().fogMode,tx=clamp(hx+cos(t*1.1)*28+sin(t*2.7)*10,fog?FOG_X+34:440,W-44),ty=clamp(hy+sin(t*1.4)*44,PAD+14,H-PAD-14);bx+=(tx-bx)*min(1,dt*4);by+=(ty-by)*min(1,dt*4);}
    else if(phase==="casting"){if(now>=imp_at)on_hit(now);else{const pr=clamp((now-cast_at)/max(1,fms),0,1),e=1-(1-pr)*(1-pr)*0.35;bx=sx+(ix-sx)*e;by=sy+(iy-sy)*e;if(rnd()<0.7)add_pt(bx+(rnd()-0.5)*16,by+(rnd()-0.5)*16,(rnd()-0.5)*60,(rnd()-0.5)*60,0.24,3.5,0);}}
    else if(phase==="resolved"&&(res==="dodge"||res==="bad_direction")&&now<imp_at+120){const pr=clamp((now-cast_at)/max(1,fms),0,1);bx=sx+(ix-sx)*pr;by=sy+(iy-sy)*pr;}
    for(let i=0;i<POOL_N;i+=1){const o=pool[i];if(!o.on)continue;o.life-=dt;if(o.life<=0){o.on=false;continue;}o.x+=o.vx*dt;o.y+=o.vy*dt;o.vx*=0.94;o.vy*=0.94;}
    draw(now);if(!dead&&!paused)raf=window.requestAnimationFrame(tick);
  }

  bind(window,"keydown",e=>{
    if(dead||e.repeat||is_field(e.target)||is_field(document.activeElement))return;
    const k=String(e.key||"").toUpperCase(),c=String(e.code||"");
    if(k==="ENTER"){if(phase==="idle"||paused||phase==="resolved"){e.preventDefault();start_round();}return;}
    if(paused||(phase!=="waiting"&&phase!=="casting"))return;
    const d=k==="D"||c==="KeyD",f=k==="F"||c==="KeyF",sp=k===" "||c==="Space";if(!d&&!f&&!sp)return;
    e.preventDefault();const p=get_p();
    if(p.strictKey&&!((p.flashKey==="D"&&d)||(p.flashKey==="F"&&f))){sfx("w");set_fb(`按错召唤师技能键！（当前闪现键为 ${p.flashKey}）`,"warning");return;}
    do_flash();
  });
  bind(canvas,"mousemove",e=>{if(dead)return;const q=pt(e);mx=q.x;my=q.y;m_in=true;});
  bind(canvas,"mouseleave",()=>{m_in=false;});
  bind(canvas,"contextmenu",e=>e.preventDefault());
  bind(canvas,"mousedown",e=>{
    if(dead)return;const q=pt(e);mx=q.x;my=q.y;m_in=true;
    if(e.button===2){e.preventDefault();if(phase==="idle"||paused)start_round();wk_on=mk_on=true;wk_x=mk_x=clamp(q.x,PAD,W-PAD);wk_y=mk_y=clamp(q.y,PAD,H-PAD);mk_t=now_ms();}
    else if(e.button===3||e.button===4){e.preventDefault();if(get_p().strictKey){sfx("w");set_fb(`按错召唤师技能键！（当前闪现键为 ${get_p().flashKey}）`,"warning");}else do_flash();}
    else if(e.button===0&&(phase==="idle"||paused||phase==="resolved"))start_round();
  });
  bind(document,"visibilitychange",()=>{if(document.hidden)pause("窗口已切到后台");});
  bind(window,"blur",()=>pause("窗口已失焦"));
  bind(host,"click",e=>{
    const t=e.target instanceof Element?e.target:null;if(!t)return;
    if(t.closest("[data-gc-lobby]")){ctx.open_lobby();return;}
    if(t.closest("[data-gc-resume]")){start_round();return;}
    const db=t.closest("[data-gc-diff]");if(db&&Object.hasOwn(DIFF_MAP,db.dataset.gcDiff)){get_p().difficulty=db.dataset.gcDiff;save_p();sync_ctl();return;}
    if(t.closest("[data-gc-fog]")){const p=get_p();p.fogMode=!p.fogMode;save_p();sync_ctl();if(phase==="waiting"&&!paused)start_round();else draw(now_ms());return;}
    if(t.closest("[data-gc-strict]")){const p=get_p();p.strictKey=!p.strictKey;save_p();sync_ctl();return;}
    if(t.closest("[data-gc-reset]")){Object.assign(get_p().malphite,{bestMs:null,bestStreak:0,attempts:0,dodges:0});streak=att=dod=0;last_ms=null;rec.length=0;save_p();sync_m();set_fb("已重置本机战绩","idle");}
  });

  sync_ctl();sync_m();start_round();
  return{
    sync(){sync_ctl();sync_m();if(!dead&&paused)draw(now_ms());},
    destroy(){
      if(dead)return;dead=true;paused=true;stop_raf();clr();
      for(const off of offs)off();offs.length=0;
      if(audio){try{audio.close?.();}catch(_){}audio=noise=null;}
      for(const i of[ime,iboss])if(i){i.onload=i.onerror=null;i.src="";}
      ime=iboss=null;canvas.width=0;canvas.height=0;canvas.remove();host.replaceChildren();
    },
    get_state:()=>({destroyed:dead,phase,paused,streak,last_ms,last_result:res,recent_avg_ms:avg_ms(),session_attempts:att,session_dodges:dod,cast_at,impact_at:imp_at,flight_ms:fms,impact_point:{x:ix,y:iy},player:{x:px,y:py,angle:pa},malphite:{x:bx,y:by},mouse:{x:mx,y:my,inside:m_in},raf_active:raf!==0,audio_active:audio!==null}),
  };
}

register_mini_game({
  id:"malphite-dodge",title:"势不可挡 · 闪现躲石头人大招",category:"反应 · 闪现微操",
  summary:"模拟召唤师峡谷对线走位与视野压力，在墨菲特猛冲落点前朝鼠标方向按下闪现逃离击飞圈。",
  controlsHint:"右键走位 · D/F 闪现 · Enter 开始",
  getStatsSummary:p=>{const m=p?.malphite;return m?.attempts?`最快反应 ${m.bestMs==null?"—":`${m.bestMs} ms`} · 最高连躲 ${m.bestStreak} 次 · 累计躲避率 ${rate_s(m.dodges,m.attempts)}`:"尚未挑战";},
  mount:mount_malphite,
});

// 页签切换与客户端选人/对局自动销毁释放资源
const leave_game=()=>{if(active_game){destroy_active_game();view="lobby";}};
const on_section=e=>(e?.detail?.name==="game-center"?on_activate():leave_game());
function on_gameflow(e){
  const d=e?.detail,ph=typeof d?.phase==="string"?d.phase:"";
  // 仅进入选人/对局阶段或无 phase 的 champselect:changed 才销毁小游戏，避免误停大厅/排队训练
  if(MATCH_PHASES.has(ph)||(!ph&&d?.changed===true)){const was=active_game!==null||view==="game";destroy_active_game();notice=PAUSE_MSG;const p=get_panel();if(p&&!p.hidden&&(was||p.childElementCount>0))render_lobby(p);return;}
  if(ph&&notice===PAUSE_MSG){notice="";const p=get_panel();if(p&&!p.hidden&&view==="lobby")render_lobby(p);}
}
const win_ev=[["deep-legends:before-section",leave_game],["deep-legends:section",on_section]];
function on_dispose(){if(disposed)return;disposed=true;destroy_active_game();for(const[ev,fn]of win_ev)window.removeEventListener(ev,fn);window.removeEventListener("deep-legends:gameflow",on_gameflow);}
function bind_globals(){
  if(bound)return;bound=true;
  for(const[ev,fn]of win_ev)window.addEventListener(ev,fn);
  if(typeof window.deepLegendsSections?.listen==="function")window.deepLegendsSections.listen("deep-legends:gameflow",on_gameflow);
  else window.addEventListener("deep-legends:gameflow",on_gameflow);
  for(const ev of["deep-legends:dispose","pagehide"])window.addEventListener(ev,on_dispose,{once:true});
}
function on_activate(){if(disposed)return;bind_globals();const p=get_panel();if(!p)return;if(view!=="game"||!active_game)render_lobby(p);void sync_keys_once();}

window.deepLegendsGameCenter=Object.freeze({
  register_mini_game,destroy_active_game,open_game,
  open_lobby:(msg="")=>{notice=msg;render_lobby();},
  mount:c=>{bind_globals();render_lobby(c);void sync_keys_once();},
  getState:()=>({view,active_game_id:active_id,notice,prefs:JSON.parse(JSON.stringify(prefs)),registered_games:[...registry.keys()],active_game_state:active_game?.get_state?.()||null}),
});
bind_globals();window.deepLegendsSections?.register?.("game-center",on_activate);
})();

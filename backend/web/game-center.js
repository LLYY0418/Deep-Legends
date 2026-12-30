(()=>{
"use strict";
const PREFS_KEY="lol-loot-game-center-v1",PAUSE_MSG="检测到正在对局，训练已自动暂停并释放内存";
const MATCH_PHASES=new Set(["ChampSelect","GameStart","InProgress","Reconnect"]);
const W=840,H=440,MAX_H=680,MIN_W=560,FOG_R=565/840,PAD=34,PR=22,BR=27,SPD=210,FD=165,MIN_C=20,IMP_R=75,NEXT_MS=1100,POOL_N=48;
const DIFFS=[["warmup","匹配热身",295,325],["ranked","排位实战",210,245],["challenger","王者极限",155,195]];
const DIFF_MAP=Object.fromEntries(DIFFS.map(([k,lb,lo,hi])=>[k,{lb,lo,hi}]));
const METRICS=[["streak","当前连躲"," gc-metric-focus"],["last","本次反应 (ms)",""],["best","最快反应 (ms)",""],["avg","近 10 次平均 (ms)",""],["rate","本轮躲避率",""]];
const {cos,sin,hypot,random:rnd,round,floor,max,min,atan2,PI}=Math,TAU=PI*2,W0=window,D0=document;
const registry=new Map();
let panel=null,view="lobby",active_id=null,active_game=null,notice="",synced=false,manual_key=false,disposed=false,bound=false,saved=false,open_gen=0,kite_p=null;
const $=(r,q)=>r.querySelector(q),$$=(r,q)=>r.querySelectorAll(q),now_ms=()=>performance.now(),et=e=>e.target instanceof Element?e.target:null;
const store=()=>globalThis.deepLegendsPreferenceStorage||globalThis.localStorage||null;
const clamp=(v,lo,hi)=>v<lo?lo:v>hi?hi:v;
const esc=v=>String(v??"").replace(/[&<>"']/g,c=>({"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;"}[c]));
const rate_s=(d,a)=>a?`${round(d/a*100)}%`:"—",ms_s=v=>v==null?"—":`${v} ms`;
const grade_s=ms=>ms<175?"王者神反应":ms<205?"宗师级":ms<240?"钻石级":ms<285?"黄金级":"极限擦边";
const is_field=el=>(el instanceof Element&&/^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName))||Boolean(el?.isContentEditable);
const set_on=(el,v)=>el?.setAttribute("aria-pressed",String(Boolean(v)));
const btn=(c,a,t)=>`<button type="button"${c?` class="${c}"`:""} ${a}>${t}</button>`;
const def_prefs=()=>({flashKey:"F",soundOn:true,strictKey:false,fogMode:false,difficulty:"ranked",malphite:{bestMs:null,bestStreak:0,attempts:0,dodges:0},kite:{hero:"ezreal",records:{}}});
function norm_prefs(r){
const p=def_prefs();if(!r||typeof r!=="object")return p;
if(r.flashKey==="D"||r.flashKey==="F")p.flashKey=r.flashKey;
for(const k of["soundOn","strictKey","fogMode"])if(typeof r[k]==="boolean")p[k]=r[k];
if(Object.hasOwn(DIFF_MAP,r.difficulty))p.difficulty=r.difficulty;
const m=r.malphite,kt=r.kite;
if(m&&typeof m==="object"){
if(Number.isFinite(m.bestMs)&&m.bestMs>0)p.malphite.bestMs=round(m.bestMs);
for(const k of["bestStreak","attempts","dodges"])if(Number.isFinite(m[k])&&m[k]>=0)p.malphite[k]=floor(m[k]);
}
if(kt&&typeof kt==="object"){
if(kt.hero==="vayne"||kt.hero==="kalista")p.kite.hero=kt.hero;
if(kt.records&&typeof kt.records==="object")p.kite.records={...kt.records};
}
return p;
}
let prefs=(()=>{try{const t=store()?.getItem(PREFS_KEY);if(!t)return def_prefs();saved=true;return norm_prefs(JSON.parse(t));}catch(_){return def_prefs();}})();
const save_prefs=()=>{try{store()?.setItem(PREFS_KEY,JSON.stringify(prefs));saved=true;}catch(_){}};
const get_panel=el=>(panel=el||panel||D0.getElementById("game-center-panel"));
async function sync_keys_once(){
if(synced||saved||manual_key||typeof fetch!=="function")return;
synced=true;
try{
const r=await fetch("/api/settings/summoner-keys",{credentials:"same-origin",cache:"no-store"});
if(!r?.ok)return;
const d=await r.json();if(manual_key||d?.mode==="pair"||(d?.flashSlot!==0&&d?.flashSlot!==1))return;
const k=d.flashSlot===0?"D":"F";
if(prefs.flashKey!==k){prefs.flashKey=k;sync_bar();active_game?.sync?.();}
}catch(_){}
}
function destroy_active_game(){open_gen++;const g=active_game;active_game=null;active_id=null;if(g)try{g.destroy();}catch(_){}}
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
const t=et(e);if(!t)return;
const q=s=>t.closest(s),kb=q("[data-gc-key]"),st=q("[data-gc-start]");
if(kb&&(kb.dataset.gcKey==="D"||kb.dataset.gcKey==="F")){manual_key=true;prefs.flashKey=kb.dataset.gcKey;save_prefs();sync_bar();active_game?.sync?.();}
else if(q("[data-gc-sound]")){prefs.soundOn=!prefs.soundOn;save_prefs();sync_bar();active_game?.sync?.();}
else if(q("[data-gc-back]")){destroy_active_game();const b=D0.getElementById("game-center-button");b?b.click():W0.dispatchEvent(new CustomEvent("deep-legends:navigate",{detail:{section:"overview"}}));}
else if(st)open_game(st.dataset.gcStart,p);
});
}
function register_mini_game(spec){
if(!spec||typeof spec.id!=="string"||typeof spec.mount!=="function")throw Error("invalid mini-game spec");
registry.set(spec.id,spec);if(panel&&view==="lobby"&&!panel.hidden)render_lobby(panel);
}
function palette(){
const rt=D0.documentElement,cs=typeof getComputedStyle==="function"?getComputedStyle(rt):null;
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
osc.onended=()=>g.disconnect?.();
g.connect(ctx.destination);osc.start?.(t);osc.stop?.(t+dur+0.02);
}
function arc(c,x,y,r,fill,stroke,lw){c.beginPath();c.arc(x,y,r,0,TAU);if(fill){c.fillStyle=fill;c.fill();}if(stroke){c.strokeStyle=stroke;c.lineWidth=lw||1.5;c.stroke();}}
function seg(c,x1,y1,x2,y2,stroke,lw){c.beginPath();c.moveTo(x1,y1);c.lineTo(x2,y2);c.strokeStyle=stroke;c.lineWidth=lw;c.stroke();}
function poly(c,pts,ox,oy,fill){c.beginPath();for(let i=0;i<pts.length;i+=2)c[i?"lineTo":"moveTo"](ox+pts[i],oy+pts[i+1]);c.closePath();c.fillStyle=fill;c.fill();}
function token(c,x,y,r,fill,ring,img,ch,ang){
c.save();c.translate(x,y);arc(c,0,0,r+4,null,ring,2);arc(c,0,0,r,fill);
if(img?.complete&&img.naturalWidth>0){c.save();c.beginPath();c.arc(0,0,r-2.5,0,TAU);c.clip();c.drawImage(img,2.5-r,2.5-r,(r-2.5)*2,(r-2.5)*2);c.restore();}
else{c.beginPath();for(let i=0;i<6;i+=1){const a=PI/3*i-PI/6;c[i?"lineTo":"moveTo"](cos(a)*r*0.62,sin(a)*r*0.62);}c.closePath();c.strokeStyle=ring;c.lineWidth=1.6;c.stroke();c.fillStyle=ring;c.font="700 13px sans-serif";c.textAlign="center";c.textBaseline="middle";c.fillText(ch,0,1);}
c.rotate(ang);c.beginPath();c.moveTo(r+10,0);c.lineTo(r+3,-5);c.lineTo(r+3,5);c.closePath();c.fillStyle=ring;c.fill();c.restore();
}
function load_icon(id){
if(typeof Image!=="function")return null;
try{const i=new Image();i.decoding="async";i.src=`/api/champion-asset?source=communitydragon&path=${encodeURIComponent(`/latest/plugins/rcp-be-lol-game-data/global/default/v1/champion-icons/${id}.png`)}`;return i;}catch(_){return null;}
}
function mount_malphite(host,ctx){
const get_p=ctx.get_prefs,save_p=ctx.save_prefs,offs=[],bind=(el,ev,fn)=>{el.addEventListener(ev,fn);offs.push(()=>el.removeEventListener(ev,fn));};
let dead=false,raf=0,ct=0,nt=0,audio=null,noise=null,ts=0,phase="idle",paused=false,streak=0,last_ms=null,res="idle",att=0,dod=0;
let cast_at=0,imp_at=0,fms=0,ix=0,iy=0,sx=640,sy=220,cd_t=0,knock_t=0,seed=0,px=250,py=220,pa=0,bx=640,by=220,hx=640,hy=220,mx=420,my=220,m_in=false;
let wk_on=false,wk_x=250,wk_y=220,mk_on=false,mk_x=0,mk_y=0,mk_t=0,gh_on=false,gh_x=0,gh_y=0,gh_tx=0,gh_ty=0,gh_t=0,p_idx=0;
let ime=load_icon(222),iboss=load_icon(54);
const rec=[],pool=Array.from({length:POOL_N},()=>({on:false,x:0,y:0,vx:0,vy:0,life:0,max:1,sz:3,k:0}));
const add_pt=(x,y,vx,vy,lf,sz,k)=>{const o=pool[p_idx];p_idx=(p_idx+1)%POOL_N;o.on=true;o.x=x;o.y=y;o.vx=vx;o.vy=vy;o.life=lf;o.max=lf;o.sz=sz;o.k=k;};
const burst=(x,y,n,v0,v1,lf,sz,k)=>{for(let i=0;i<n;i+=1){const a=TAU*i/n+(rnd()-0.5)*0.45,sp=v0+rnd()*(v1-v0);add_pt(x,y,cos(a)*sp,sin(a)*sp,lf,sz,k);}};
function ensure_audio(){
if(dead||!get_p().soundOn)return null;
if(!audio){const C=W0.AudioContext||W0.webkitAudioContext;if(!C)return null;try{audio=new C();}catch(_){return null;}}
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
host.innerHTML=`<div class="gc-stage-bar">${btn("gc-btn","data-gc-lobby","← 返回大厅")}<div class="gc-group"><div class="gc-seg" role="group" aria-label="难度档位">${DIFFS.map(([k,lb])=>btn("",`data-gc-diff="${k}" aria-pressed="${pi.difficulty===k}"`,lb)).join("")}</div>${btn("gc-chip",`data-gc-fog aria-pressed="${pi.fogMode}"`,"草丛迷雾")}${btn("gc-chip",`data-gc-strict aria-pressed="${pi.strictKey}"`,"严格键位")}${btn("gc-btn","data-gc-reset","重置战绩")}</div></div><dl class="gc-metrics">${METRICS.map(([k,lb,c])=>`<div class="gc-metric${c}"><dt>${lb}</dt><dd data-gc-m="${k}">${k==="streak"?"0":"—"}</dd></div>`).join("")}</dl><div class="gc-arena-shell"><canvas class="gc-canvas" aria-label="势不可挡闪现训练竞技场"></canvas><div class="gc-arena-overlay" data-gc-ov hidden><div class="gc-overlay-card"><strong data-gc-ov-t>训练已暂停</strong><p data-gc-ov-p>点击画布或按 Enter 继续训练。</p>${btn("gc-btn gc-btn-primary","data-gc-resume","继续训练 / Enter")}</div></div><div class="gc-feedback-bar"><span class="gc-feedback" data-gc-fb data-tone="idle" role="status" aria-live="polite">保持走位，紧盯墨菲特起手动作…</span><span class="gc-muted" data-gc-hints></span></div></div>`;
const sh_el=$(host,".gc-arena-shell"),fb_el=$(host,".gc-feedback-bar"),canvas=$(host,".gc-canvas"),c2d=canvas.getContext?.("2d")||null,ov=$(host,"[data-gc-ov]"),ov_t=$(host,"[data-gc-ov-t]"),ov_p=$(host,"[data-gc-ov-p]"),fb=$(host,"[data-gc-fb]"),hints=$(host,"[data-gc-hints]");
const mel=Object.fromEntries(METRICS.map(([k])=>[k,$(host,`[data-gc-m="${k}"]`)]));
const gbr=el=>el?.getBoundingClientRect?.(),gdpr=()=>min(W0.devicePixelRatio||1,2);
let aw=W,ah=H,ww=W,wh=H,sc=1,fx=round(W*FOG_R),dpr=gdpr(),pr_r=false;
const cx=v=>clamp(v,PAD,ww-PAD),cy=v=>clamp(v,PAD,wh-PAD);
function rsz(force){
if(dead)return;
const sr=gbr(sh_el),sw=sh_el.clientWidth||sr?.width||0,nd=gdpr(),ih=W0.innerHeight||0;
const vp=sw&&gbr(panel?.closest?.(".app-scroll")),vh=vp?.height>0?min(vp.bottom,ih||vp.bottom):ih;
const cr=sw?null:gbr(canvas),w=round(sw?max(320,sw):(cr?.width||W));
const h=clamp(round(sw?(vh>0?vh-(sr?.top>0?sr.top:214)-(gbr(fb_el)?.height||fb_el?.offsetHeight||42)-18:H):(cr?.height||H)),H,MAX_H);
if(!force&&w===aw&&h===ah&&nd===dpr)return;
if(!force&&(phase==="waiting"||phase==="casting")){pr_r=true;return;}
pr_r=false;dpr=nd;aw=w;ah=h;sc=min(h/H,w/MIN_W);ww=w/sc;wh=h/sc;fx=round(ww*FOG_R);
sh_el.style.setProperty("--gc-canvas-h",`${h}px`);canvas.width=round(w*dpr);canvas.height=round(h*dpr);
px=cx(px);py=cy(py);bx=cx(bx);by=cy(by);ix=cx(ix);iy=cy(iy);draw(now_ms());
}
const set_fb=(t,tn="idle")=>{fb.textContent=t;fb.dataset.tone=tn;};
const bad_key=()=>{sfx("w");set_fb(`按错召唤师技能键！（当前闪现键为 ${get_p().flashKey}）`,"warning");};
const avg_ms=()=>rec.length?round(rec.reduce((a,b)=>a+b,0)/rec.length):null;
const clr=()=>{if(ct){clearTimeout(ct);ct=0;}if(nt){clearTimeout(nt);nt=0;}};
const stop_raf=()=>{if(raf){W0.cancelAnimationFrame(raf);raf=0;}};
const sched=()=>{clr();nt=setTimeout(()=>{nt=0;if(!dead&&!paused)start_round();},NEXT_MS);};
const end_r=()=>{sync_m();if(pr_r)rsz(1);sched();};
const sync_m=()=>{const m=get_p().malphite;mel.streak.textContent=String(streak);mel.last.textContent=ms_s(last_ms);mel.best.textContent=ms_s(m.bestMs);mel.avg.textContent=ms_s(avg_ms());mel.rate.textContent=rate_s(dod,att);};
const sync_ctl=()=>{const p=get_p();for(const b of $$(host,"[data-gc-diff]"))set_on(b,b.dataset.gcDiff===p.difficulty);set_on($(host,"[data-gc-fog]"),p.fogMode);set_on($(host,"[data-gc-strict]"),p.strictKey);hints.textContent=p.strictKey?`右键走位 · 仅 ${p.flashKey} 键闪现（严格） · Enter 继续`:`右键走位 · ${p.flashKey} / 另一召唤师键 / Space / 侧键闪现`;};
function draw(now){
if(!c2d)return;
const c=c2d,pal=palette(),p=get_p(),fog=p.fogMode,rx=ww/W;
c.save();c.scale(dpr*sc,dpr*sc);
const g=c.createLinearGradient(0,0,ww,wh);g.addColorStop(0,pal.bg0);g.addColorStop(1,pal.bg1);
c.fillStyle=g;c.fillRect(0,0,ww,wh);
poly(c,[310*rx,0,490*rx,0,350*rx,wh,170*rx,wh],0,0,pal.river);
c.beginPath();for(let x=40;x<ww;x+=40){c.moveTo(x,0);c.lineTo(x,wh);}for(let y=40;y<wh;y+=40){c.moveTo(0,y);c.lineTo(ww,y);}
c.strokeStyle=pal.grid;c.lineWidth=1;c.stroke();
if(fog){const fw=ww-fx-24,fh=wh-64;c.fillStyle=pal.fog0;c.fillRect(fx,32,fw,fh);c.strokeStyle=pal.fog1;c.lineWidth=2;c.setLineDash([8,6]);c.strokeRect(fx,32,fw,fh);c.setLineDash([]);c.fillStyle=pal.fog1;c.font="600 12px sans-serif";c.fillText("迷雾草丛 · 无视野区",fx+14,54);}
if(mk_on){const age=(now-mk_t)/420;if(age>=1)mk_on=false;else{const off=14*(1-age)+3;c.globalAlpha=1-age;for(let i=0;i<4;i+=1){const a=PI/2*i;seg(c,mk_x+cos(a)*(off+6),mk_y+sin(a)*(off+6),mk_x+cos(a)*off,mk_y+sin(a)*off,pal.ok,2);}c.globalAlpha=1;}}
const vis=!fog||bx<=fx||phase==="resolved";
if((phase==="casting"&&vis)||(phase==="resolved"&&res!=="early_flash"&&now-cast_at<950)){
const pr=clamp((now-cast_at)/max(1,fms),0,1);
arc(c,ix,iy,IMP_R,"rgba(224,72,62,0.16)",pal.bad,2.4);arc(c,ix,iy,max(6,IMP_R*pr),null,"rgba(255,138,76,0.72)",2);
for(let i=0;i<6;i+=1){const a=PI/3*i+0.3;seg(c,ix+cos(a)*14,iy+sin(a)*14,ix+cos(a)*(IMP_R-6),iy+sin(a)*(IMP_R-6),"rgba(255,108,68,0.45)",1.4);}
}
if(m_in&&(phase==="waiting"||phase==="casting")){
const dx=mx-px,dy=my-py,d=hypot(dx,dy);
if(d>=MIN_C){const fd=min(d,FD),tx=cx(px+dx/d*fd),ty=cy(py+dy/d*fd);c.setLineDash([5,6]);seg(c,px,py,tx,ty,"rgba(240,190,92,0.42)",1.5);c.setLineDash([]);arc(c,tx,ty,7,null,"rgba(240,190,92,0.65)",1.5);}
}
if(gh_on){const age=(now-gh_t)/480;if(age>=1)gh_on=false;else{c.globalAlpha=(1-age)*0.72;seg(c,gh_x,gh_y,gh_tx,gh_ty,pal.gold,3*(1-age)+1);arc(c,gh_x,gh_y,PR*(1-age*0.2),null,pal.gold,2);arc(c,gh_tx,gh_ty,PR+age*26,null,pal.gold,2);c.globalAlpha=1;}}
const kl=max(0,knock_t-now),lift=kl>0?sin(kl/700*PI)*26:0,shk=kl>0?sin(now*0.08)*3.5:0;
if(lift>0){c.beginPath();c.ellipse(px,py+PR*0.75,PR*0.75,7,0,0,TAU);c.fillStyle="rgba(0,0,0,0.34)";c.fill();}
token(c,px+shk,py-lift,PR,"rgb(22 52 72)",pal.gold,ime,"己",pa);
if(vis){if(phase==="casting")arc(c,bx,by,BR+10,"rgba(232,74,48,0.28)");token(c,bx,by,BR,"rgb(68 24 22)",pal.bad,iboss,"石",atan2((phase==="casting"?iy:py)-by,(phase==="casting"?ix:px)-bx));}
for(let i=0;i<POOL_N;i+=1){const o=pool[i];if(!o.on)continue;c.globalAlpha=clamp(o.life/o.max,0,1);arc(c,o.x,o.y,o.sz,o.k?pal.gold:pal.bad);}
c.globalAlpha=1;
const x0=ww-64,y0=wh-64,hs=46;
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
if(get_p().fogMode&&bx>fx+38)bx=fx+34;
sx=bx;sy=by;phase="casting";sfx("ult");burst(sx,sy,12,60,170,0.36,4.5,0);set_fb("墨菲特施放势不可挡！立即闪现！","warning");
}
function start_round(){
if(dead)return;
clr();paused=false;ov.hidden=true;ensure_audio();
if(pr_r)rsz(1);
px=clamp(ww*240/W+(rnd()-0.5)*60,PAD,max(PAD,fx-PAD-40));py=cy(wh/2+(rnd()-0.5)*90);pa=0;wk_on=false;
const fog=get_p().fogMode;
hx=fog?clamp(fx+(ww-fx-PAD)*(0.35+rnd()*0.25),fx+34,ww-44):clamp(ww*(595+rnd()*90)/W,ww*0.55,ww-44);
hy=clamp(wh*(140+rnd()*160)/H,PAD+14,wh-PAD-14);bx=hx;by=hy;
seed=rnd()*TAU;knock_t=0;phase="waiting";res="waiting";
set_fb(fog?"草丛视野受限，保持走位随时防开团…":"保持走位，紧盯墨菲特起手动作…","idle");
ct=setTimeout(()=>{ct=0;launch_ult();},950+rnd()*3550);
if(!raf){ts=now_ms();raf=W0.requestAnimationFrame(tick);}
}
const fail_r=(r,msg,tn)=>{phase="resolved";res=r;last_ms=null;streak=0;att++;get_p().malphite.attempts++;save_p();set_fb(msg,tn);end_r();};
function on_hit(now){bx=ix;by=iy;knock_t=now+700;sfx("hit");burst(ix,iy,18,80,230,0.48,5,0);fail_r("hit",`被势不可挡击飞！（窗口 ${round(fms)} ms）`,"danger");}
function do_flash(){
if(dead||paused||(phase!=="waiting"&&phase!=="casting"))return;
const now=now_ms();if(phase==="casting"&&now>=imp_at){on_hit(now);return;}
const ox=px,oy=py,dx=mx-ox,dy=my-oy,dist=hypot(dx,dy);
let nx,ny;
if(m_in&&dist>=MIN_C){const fd=min(dist,FD);nx=cx(ox+dx/dist*fd);ny=cy(oy+dy/dist*fd);pa=atan2(dy,dx);}
else if(m_in&&phase==="casting"&&hypot(mx-ix,my-iy)<=IMP_R){nx=cx(mx);ny=cy(my);}
else{nx=cx(ox+cos(pa)*FD);ny=cy(oy+sin(pa)*FD);}
px=nx;py=ny;wk_on=false;cd_t=now+NEXT_MS;gh_on=true;gh_x=ox;gh_y=oy;gh_tx=nx;gh_ty=ny;gh_t=now;
sfx("flash");burst(ox,oy,14,55,160,0.42,4.5,1);burst(nx,ny,10,40,120,0.34,3.8,1);
if(phase==="waiting"){clr();fail_r("early_flash","空闪！墨菲特尚未开大，闪现已交掉","warning");return;}
const m=get_p().malphite,ms=max(1,round(now-cast_at)),out=hypot(px-ix,py-iy)>IMP_R;
last_ms=ms;phase="resolved";att++;m.attempts++;
if(out){res="dodge";streak++;dod++;m.dodges++;rec.push(ms);if(rec.length>10)rec.shift();if(m.bestMs===null||ms<m.bestMs)m.bestMs=ms;if(streak>m.bestStreak)m.bestStreak=streak;save_p();set_fb(`完美躲开！反应 ${ms} ms · ${grade_s(ms)}`,"success");}
else{res="bad_direction";streak=0;knock_t=now+680;save_p();sfx("hit");set_fb(`撞进落点！反应 ${ms} ms，但鼠标未拉出击飞圈`,"danger");}
end_r();
}
function pause(title){
if(dead||paused)return;
paused=true;stop_raf();clr();try{audio?.suspend?.();}catch(_){}
ov_t.textContent=title;ov_p.textContent="窗口切换至后台时已自动暂停渲染与计时，点击画布或按 Enter 继续。";ov.hidden=false;set_fb("已暂停，点击画布或按 Enter 继续","idle");
}
function pt(e){const r=gbr(canvas),w=r?.width,h=r?.height;return{x:clamp(w?(e.clientX-r.left)/w*ww:(+(e.offsetX??e.clientX??ww/2))/sc,0,ww),y:clamp(h?(e.clientY-r.top)/h*wh:(+(e.offsetY??e.clientY??wh/2))/sc,0,wh)};}
function tick(now){
raf=0;if(dead||paused)return;
const dt=ts?min(0.05,max(0,(now-ts)/1000)):0.016;ts=now;
if(wk_on&&now>=knock_t){const dx=wk_x-px,dy=wk_y-py,d=hypot(dx,dy),mv=SPD*dt;if(d<=mv||d<1){px=wk_x;py=wk_y;wk_on=false;}else{px=cx(px+dx/d*mv);py=cy(py+dy/d*mv);pa=atan2(dy,dx);}}
if(phase==="waiting"){const t=now*0.0022+seed,fog=get_p().fogMode,tx=clamp(hx+cos(t*1.1)*28+sin(t*2.7)*10,fog?fx+34:ww*440/W,ww-44),ty=clamp(hy+sin(t*1.4)*44,PAD+14,wh-PAD-14);bx+=(tx-bx)*min(1,dt*4);by+=(ty-by)*min(1,dt*4);}
else if(phase==="casting"){if(now>=imp_at)on_hit(now);else{const pr=clamp((now-cast_at)/max(1,fms),0,1),e=1-(1-pr)*(1-pr)*0.35;bx=sx+(ix-sx)*e;by=sy+(iy-sy)*e;if(rnd()<0.7)add_pt(bx+(rnd()-0.5)*16,by+(rnd()-0.5)*16,(rnd()-0.5)*60,(rnd()-0.5)*60,0.24,3.5,0);}}
else if(phase==="resolved"&&(res==="dodge"||res==="bad_direction")&&now<imp_at+120){const pr=clamp((now-cast_at)/max(1,fms),0,1);bx=sx+(ix-sx)*pr;by=sy+(iy-sy)*pr;}
for(let i=0;i<POOL_N;i+=1){const o=pool[i];if(!o.on)continue;o.life-=dt;if(o.life<=0){o.on=false;continue;}o.x+=o.vx*dt;o.y+=o.vy*dt;o.vx*=0.94;o.vy*=0.94;}
draw(now);if(!dead&&!paused)raf=W0.requestAnimationFrame(tick);
}
bind(W0,"keydown",e=>{
if(dead||e.repeat||is_field(e.target)||is_field(D0.activeElement))return;
const k=String(e.key||"").toUpperCase(),c=String(e.code||"");
if(k==="ENTER"){if(phase==="idle"||paused||phase==="resolved"){e.preventDefault();start_round();}return;}
if(paused||(phase!=="waiting"&&phase!=="casting"))return;
const d=k==="D"||c==="KeyD",f=k==="F"||c==="KeyF",sp=k===" "||c==="Space";if(!d&&!f&&!sp)return;
e.preventDefault();const p=get_p();
if(p.strictKey&&!((p.flashKey==="D"&&d)||(p.flashKey==="F"&&f))){bad_key();return;}
do_flash();
});
bind(canvas,"mousemove",e=>{if(dead)return;const q=pt(e);mx=q.x;my=q.y;m_in=true;});
bind(canvas,"mouseleave",()=>{m_in=false;});
bind(canvas,"contextmenu",e=>e.preventDefault());
bind(canvas,"mousedown",e=>{
if(dead)return;const q=pt(e);mx=q.x;my=q.y;m_in=true;
if(e.button===2){e.preventDefault();if(phase==="idle"||paused)start_round();wk_on=mk_on=true;wk_x=mk_x=cx(q.x);wk_y=mk_y=cy(q.y);mk_t=now_ms();}
else if(e.button===3||e.button===4){e.preventDefault();if(get_p().strictKey)bad_key();else do_flash();}
else if(e.button===0&&(phase==="idle"||paused||phase==="resolved"))start_round();
});
bind(D0,"visibilitychange",()=>{if(D0.hidden)pause("窗口已切到后台");});
bind(W0,"blur",()=>pause("窗口已失焦"));
bind(W0,"resize",()=>rsz());
if(typeof W0.ResizeObserver==="function"){const ro=new W0.ResizeObserver(()=>rsz());ro.observe(sh_el);offs.push(()=>ro.disconnect());}
bind(host,"click",e=>{
const t=et(e);if(!t)return;
const q=s=>t.closest(s),db=q("[data-gc-diff]"),p=get_p();
if(q("[data-gc-lobby]"))ctx.open_lobby();
else if(q("[data-gc-resume]"))start_round();
else if(db&&Object.hasOwn(DIFF_MAP,db.dataset.gcDiff)){p.difficulty=db.dataset.gcDiff;save_p();sync_ctl();}
else if(q("[data-gc-fog]")){p.fogMode=!p.fogMode;save_p();sync_ctl();if(phase==="waiting"&&!paused)start_round();else draw(now_ms());}
else if(q("[data-gc-strict]")){p.strictKey=!p.strictKey;save_p();sync_ctl();}
else if(q("[data-gc-reset]")){Object.assign(p.malphite,{bestMs:null,bestStreak:0,attempts:0,dodges:0});streak=att=dod=0;last_ms=null;rec.length=0;save_p();sync_m();set_fb("已重置本机战绩","idle");}
});
sync_ctl();sync_m();rsz(1);start_round();
return{
sync(){sync_ctl();sync_m();if(!dead&&paused)draw(now_ms());},
destroy(){
if(dead)return;dead=true;paused=true;stop_raf();clr();
for(const off of offs)off();offs.length=0;
if(audio){try{audio.close?.();}catch(_){}audio=noise=null;}
for(const i of[ime,iboss])if(i){i.onload=i.onerror=null;i.removeAttribute?i.removeAttribute("src"):(i.src="");}
ime=iboss=null;canvas.width=0;canvas.height=0;canvas.remove();host.replaceChildren();
},
get_state:()=>({destroyed:dead,phase,paused,streak,last_ms,last_result:res,recent_avg_ms:avg_ms(),session_attempts:att,session_dodges:dod,cast_at,impact_at:imp_at,flight_ms:fms,impact_point:{x:ix,y:iy},player:{x:px,y:py,angle:pa},malphite:{x:bx,y:by},mouse:{x:mx,y:my,inside:m_in},arena:{width:aw,height:ah,world_w:ww,world_h:wh,scale:sc,fog_x:fx,dpr,pending_resize:pr_r},raf_active:raf!==0,audio_active:audio!==null}),
};
}
register_mini_game({
id:"malphite-dodge",title:"势不可挡 · 闪现躲石头人大招",category:"反应 · 闪现微操",
summary:"模拟召唤师峡谷对线走位与视野压力，在墨菲特猛冲落点前朝鼠标方向按下闪现逃离击飞圈。",
controlsHint:"右键走位 · D/F 闪现 · Enter 开始",
getStatsSummary:p=>{const m=p?.malphite;return m?.attempts?`最快反应 ${m.bestMs==null?"—":`${m.bestMs} ms`} · 最高连躲 ${m.bestStreak} 次 · 累计躲避率 ${rate_s(m.dodges,m.attempts)}`:"尚未挑战";},
mount:mount_malphite,
});
register_mini_game({
id:"kite-trainer",title:"极限走A",category:"走A · 技能拉扯",
summary:"60 秒走A躲控训练，可切换伊泽瑞尔、薇恩、卡莉丝塔。",
controlsHint:"右键/A 走A · S 停 · Q/E · D/F 闪现",
getStatsSummary:p=>{let g=0,b=0,q="";for(const r of Object.values(p?.kite?.records||{}))if(r?.[2]){b=max(b,r[0]|0);if("DCBAS".indexOf(r[1])>"DCBAS".indexOf(q))q=r[1];g+=r[2]|0;}return g?`最高 ${q||"D"} · ${b} 分 · ${g} 局`:"尚未挑战";},
mount(host,ctx){
let m=W0.deepLegendsKiteMount;if(m)return m(host,ctx);
const gen=open_gen,nd=()=>!disposed&&view==="game"&&active_id==="kite-trainer",ok=()=>!dead&&gen===open_gen&&nd();
let dead=false,fn=e=>{const t=et(e);if(t?.closest("[data-gc-retry]"))open_game("kite-trainer");else if(t?.closest("[data-gc-lobby]"))ctx.open_lobby();};
host.innerHTML='<div class="gc-card"><p>正在加载…</p></div>';host.addEventListener("click",fn);
(kite_p||=(m!==null&&W0.deepLegendsSections?.load?W0.deepLegendsSections.load("game-center-kite"):new Promise((rs,rj)=>{const s=D0.createElement("script"),dn=ok=>{s.onload=s.onerror=null;ok?rs():(s.remove(),rj());};s.src="/game-center-kite.js";s.onload=()=>dn(W0.deepLegendsKiteMount);s.onerror=()=>dn();D0.head.append(s);})).finally(()=>{kite_p=null;})).then(()=>{
if(ok()&&panel?.hidden)leave_game();
m=W0.deepLegendsKiteMount;
if(ok()&&m){host.removeEventListener("click",fn);active_game=m(host,ctx);}
else if(!nd())m?.unload?.();
}).catch(()=>{
if(ok())host.innerHTML=`<div class="gc-card"><p>加载未完成，请重试。</p><div class="gc-group">${btn("gc-btn gc-btn-primary","data-gc-retry","重新加载")}${btn("gc-btn","data-gc-lobby","← 返回大厅")}</div></div>`;
});
return{destroy(){dead=true;host.removeEventListener("click",fn);host.replaceChildren();}};
},
});
const leave_game=()=>{if(active_game){destroy_active_game();view="lobby";}};
const on_section=e=>(e?.detail?.name==="game-center"?on_activate():leave_game());
function on_gameflow(e){
const d=e?.detail,ph=typeof d?.phase==="string"?d.phase:"";
if(MATCH_PHASES.has(ph)||(!ph&&d?.changed===true)){const was=active_game!==null||view==="game";destroy_active_game();notice=PAUSE_MSG;const p=get_panel();if(p&&!p.hidden&&(was||p.childElementCount>0))render_lobby(p);return;}
if(ph&&notice===PAUSE_MSG){notice="";const p=get_panel();if(p&&!p.hidden&&view==="lobby")render_lobby(p);}
}
const win_ev=[["deep-legends:before-section",leave_game],["deep-legends:section",on_section]];
function on_dispose(){if(disposed)return;disposed=true;destroy_active_game();for(const[ev,fn]of win_ev)W0.removeEventListener(ev,fn);W0.removeEventListener("deep-legends:gameflow",on_gameflow);}
function bind_globals(){
if(bound)return;bound=true;
for(const[ev,fn]of win_ev)W0.addEventListener(ev,fn);
if(typeof W0.deepLegendsSections?.listen==="function")W0.deepLegendsSections.listen("deep-legends:gameflow",on_gameflow);
else W0.addEventListener("deep-legends:gameflow",on_gameflow);
for(const ev of["deep-legends:dispose","pagehide"])W0.addEventListener(ev,on_dispose,{once:true});
}
function on_activate(){if(disposed)return;bind_globals();const p=get_panel();if(!p)return;if(view!=="game"||!active_game)render_lobby(p);void sync_keys_once();}
W0.deepLegendsGameCenter=Object.freeze({
register_mini_game,destroy_active_game,open_game,
kit:Object.freeze({palette,tone,arc,seg,token,load_icon,is_field,set_on,btn,esc,clamp,rate_s}),
open_lobby:(msg="")=>{notice=msg;render_lobby();},
mount:c=>{bind_globals();render_lobby(c);void sync_keys_once();},
getState:()=>({view,active_game_id:active_id,notice,prefs:JSON.parse(JSON.stringify(prefs)),registered_games:[...registry.keys()],active_game_state:active_game?.get_state?.()||null}),
});
bind_globals();W0.deepLegendsSections?.register?.("game-center",on_activate);
})();

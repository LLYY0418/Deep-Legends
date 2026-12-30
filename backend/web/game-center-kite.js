(()=>{
"use strict";
// 极限走A：60s 走A躲控训练（1/120s 固定步长，静态 TypedArray 池，循环零对象分配）
const W0=window,D0=document,{cos,sin,hypot,atan2,sqrt,min,max,floor,round,PI,random}=Math,TAU=PI*2;
let scr=D0.currentScript;
const GU_PX=0.4125,DT=1/120,MAX_ACC=0.05,DRAW_GAP=1000/146,MAX_PX=1_500_000,MAX_DPR=1.5;
const BW=840,BH=440,MAX_H=680,MIN_W=560,WALL=36,PR=54,FLASH_D=400,FLASH_CD=20,DUR=60,MAX_HP=5;
const MAX_E=6,MAX_P=12,MAX_PT=32,KAL_B=0.36/0.694;
const E_MEL=1,E_BLZ=2,E_MRG=3,E_ICON=[0,86,53,25],E_RAD=[0,58,64,56],E_BG=["","rgb(72 28 28)","rgb(76 58 22)","rgb(54 28 74)"],E_CH=["","战","钩","锢"];
const P_AA=1,P_EZQ=2,P_EZE=3,P_VNE=4,P_KLQ=5,P_BLZ=6,P_MRG=7,P_SEG=[null,[34,14,8],[75,30,22],null,null,[85,35,14]];
const A_IDLE=0,A_WIND=1,A_CAST=2,A_DASH=3;
const C_NONE=0,C_MOVE=1,C_ATKT=2,C_ATKM=3,C_STOP=4,C_Q=5,C_E=6;
const K_EZQ=1,K_EZE=2,K_VNE=3,K_KLQ=4;
const C_DK="rgba(12,18,26,0.72)",C_PU="rgba(156,82,224,0.3)",C_RD="rgba(224,92,92,0.24)",C_GD="rgba(240,190,92,0.32)";
const dec=(v,d)=>v>d?v-d:0,grade_of=(s,ok)=>s>=1450&&ok?"S":s>=1050?"A":s>=700?"B":s>=360?"C":"D";

// 三档难度与三英雄表
const DIFF_ARR=[
["warmup","匹配热身",0.9,270,0.32,0.28,3.6],
["ranked","排位实战",1.3,300,0.64,0.15,2.8],
["challenger","王者极限",1.9,330,0.86,0.07,2.2],
].map(([key,label,as,ems,lead,err,ccd])=>({key,label,as,ems,lead,err,ccd}));
const DIFFS=Object.fromEntries(DIFF_ARR.map(d=>[d.key,d]));
const HERO_ARR=[
[0,"ezreal",81,"伊泽瑞尔","伊",325,550,2000,0.18839,4.5,10,62,124,88,0,0,0,0],
[1,"vayne",67,"薇恩","薇",330,550,2000,0.17544,3,10,68,0,62,56,102,108,0],
[2,"kalista",429,"卡莉丝塔","卡",330,525,2600,0.36,6,8,37,64,0,0,0,0,33],
].map(([hk,id,cid,name,ch,ms,rng,aspd,wu,qcd,ecd,ad,qd,ed,qb,wb,wlb,eb])=>({hk,id,cid,name,ch,ms,rng,aspd,wu,qcd,ecd,ad,qd,ed,qb,wb,wlb,eb,es:21}));
const HEROES=Object.fromEntries(HERO_ARR.map(h=>[h.id,h]));
const HUDS=[["t","剩余时间","60.0s",""],["h","血量","5 / 5",""],["s","分数","0"," gc-metric-focus"],["c","连击","0",""],["k","Q / E / 闪现","Q就绪 · E就绪 · F就绪",""]];

// 静态定长池（约 1.7KiB）
const [e_on,e_tp,e_sp]=Array.from({length:3},()=>new Uint8Array(MAX_E)),e_id=new Int32Array(MAX_E);
const [e_x,e_y,e_r,e_hp,e_mhp,e_ang,e_cd,e_cast,e_ax,e_ay,e_stn,e_kvx,e_kvy,e_krem,e_frz,e_spt]=Array.from({length:16},()=>new Float32Array(MAX_E));
const [p_on,p_kd,p_fg]=Array.from({length:3},()=>new Uint8Array(MAX_P)),p_tg=new Int8Array(MAX_P),p_tid=new Int32Array(MAX_P);
const [p_x,p_y,p_vx,p_vy,p_r,p_rem,p_dmg,p_gap]=Array.from({length:8},()=>new Float32Array(MAX_P));
const [pt_on,pt_c]=Array.from({length:2},()=>new Uint8Array(MAX_PT));
const [pt_x,pt_y,pt_vx,pt_vy,pt_lf,pt_mx,pt_sz]=Array.from({length:7},()=>new Float32Array(MAX_PT));
const clr_pools=[e_on,e_sp,e_spt,e_stn,e_krem,e_cast,e_frz,p_on,pt_on];

let seg_t=0;
function seg_d2(px,py,x0,y0,x1,y1){
const dx=x1-x0,dy=y1-y0,l2=dx*dx+dy*dy;
let t=l2>1e-6?((px-x0)*dx+(py-y0)*dy)/l2:0;
t=t<0?0:t>1?1:t;seg_t=t;
const qx=x0+t*dx-px,qy=y0+t*dy-py;
return qx*qx+qy*qy;
}

function mount_kite(host,ctx){
const {palette,tone,arc,seg,token,load_icon,is_field,set_on,btn,esc,clamp,rate_s}=W0.deepLegendsGameCenter.kit;
const get_p=ctx.get_prefs,save_p=ctx.save_prefs,offs=[];
const bind=(el,ev,fn)=>{el.addEventListener(ev,fn);offs.push(()=>el.removeEventListener(ev,fn));};

let rng_s=0,seeded=false,pt_i=0;
const rnd=()=>seeded?((rng_s=(rng_s*1664525+1013904223)>>>0)/4294967296):random();

const ip=get_p();
if(!ip.kite||typeof ip.kite!=="object")ip.kite={hero:"ezreal",records:{}};
if(!HEROES[ip.kite.hero])ip.kite.hero="ezreal";
if(!ip.kite.records||typeof ip.kite.records!=="object")ip.kite.records={};
let hero=HEROES[ip.kite.hero],cas_on=false,cas_v=1.5;

host.innerHTML=`<div class="gc-stage-bar">${btn("gc-btn","data-kt-lobby","← 返回大厅")}<div class="gc-group"><div class="gc-seg" role="group" aria-label="切换英雄">${HERO_ARR.map(h=>btn("",`data-kt-hero="${h.id}" aria-pressed="${h.id===hero.id}"`,`<span class="gc-av">${h.ch}</span>${esc(h.name)}`)).join("")}</div><div class="gc-seg" role="group" aria-label="难度档位">${DIFF_ARR.map(d=>btn("",`data-kt-diff="${d.key}" aria-pressed="${ip.difficulty===d.key}"`,d.label)).join("")}</div>${btn("gc-chip",'data-kt-cas aria-pressed="false"',"自定义攻速")}<label class="gc-key-group" data-kt-cas-box hidden><input type="range" min="0.7" max="2.5" step="0.1" value="1.5" data-kt-cas-in aria-label="攻速"><span data-kt-cas-val>1.5</span></label></div></div><dl class="gc-metrics">${HUDS.map(([k,l,v,c])=>`<div class="gc-metric${c}"><dt>${l}</dt><dd data-kh="${k}">${v}</dd></div>`).join("")}</dl><div class="gc-arena-shell" data-kite="1"><canvas class="gc-canvas" aria-label="极限走A竞技场"></canvas><div class="gc-arena-overlay" data-kt-ov hidden><div class="gc-overlay-card" data-kt-card></div></div></div>`;

const $=q=>host.querySelector(q),$$=q=>host.querySelectorAll(q);
const sh_el=$(".gc-arena-shell"),canvas=$(".gc-canvas"),c2d=canvas.getContext?.("2d")||null,ov_el=$("[data-kt-ov]"),card_el=$("[data-kt-card]");
const cas_btn=$("[data-kt-cas]"),cas_box=$("[data-kt-cas-box]"),cas_in=$("[data-kt-cas-in]"),cas_txt=$("[data-kt-cas-val]");
const [nd_t,nd_h,nd_s,nd_c,nd_k]=HUDS.map(([k])=>$(`[data-kh="${k}"]`).firstChild);

// 按需头像与单例音效
let h_img=null;
const e_imgs=[null,null,null,null],drop_img=im=>{if(im){im.onload=im.onerror=null;im.removeAttribute?im.removeAttribute("src"):(im.src="");}};
function sync_h_img(){
drop_img(h_img);h_img=load_icon(hero.cid);
for(const b of $$("[data-kt-hero]")){
const av=b.querySelector(".gc-av"),hid=b.dataset.ktHero,old=av?.querySelector("img");
if(old){drop_img(old);old.remove();}
if(av){
av.textContent=HEROES[hid].ch;
if(hid===hero.id&&h_img?.src){const im=D0.createElement("img");im.alt="";im.onerror=()=>{drop_img(im);av.textContent=hero.ch;};im.src=h_img.src;av.replaceChildren(im);}
}
}
}
const need_e_img=t=>{if(!e_imgs[t])e_imgs[t]=load_icon(E_ICON[t]);};

let audio=null,no_mot=false,aud_ms=0;
function get_aud(){
if(dead||!get_p().soundOn)return null;
if(!audio){const C=W0.AudioContext||W0.webkitAudioContext;if(!C)return null;try{audio=new C();}catch(_){return null;}}
if(audio.state==="suspended")try{audio.resume?.();}catch(_){}
return audio;
}
const SFX=[null,["triangle",520,310,0.055,0.08],["sine",740,1180,0.085,0.11],["sawtooth",145,52,0.18,0.2,480,150],["triangle",620,1240,0.12,0.12],["triangle",820,1560,0.11,0.13]];
function sfx(k){
const now=performance.now();if(now-aud_ms<28)return;
const a=get_aud(),s=SFX[k];if(!a||!s)return;
aud_ms=now;try{tone(a,...s);if(k===4)tone(a,"sine",930,1620,0.12,0.08);}catch(_){}
}

let c_pri="rgb(217 164 65)",c_gold="rgb(240 190 92)",c_ok="rgb(76 175 125)",c_bad="rgb(224 92 92)",lt_mode=false;
function sync_pal(){
const p=palette();c_pri=p.pri;c_gold=p.gold;c_ok=p.ok;c_bad=p.bad;lt_mode=p.bg0.includes("232");
try{no_mot=Boolean(W0.matchMedia?.("(prefers-reduced-motion: reduce)")?.matches);}catch(_){no_mot=false;}
}

let dead=false,raf=0,cd_tm=0,css_w=BW,css_h=BH,dpr=1,vsc=1,wpx_w=BW,wpx_h=BH,aw=BW/GU_PX,ah=BH/GU_PX,pend_rsz=false;
let phase="playing",paused=false,res_cd=0,elapsed=0,acc=0,last_ms=0,draw_ms=0;
let px=900,py=530,pang=0,mx=1100,my=530,hp=MAX_HP,score=0,combo=0,vx_p=0,vy_p=0;
let aa_cd=0,sk_q=0,sk_e=0,fl_cd=0,act=A_IDLE,act_t=0,act_tot=0,act_k=0,act_tg=-1,act_uid=0,act_x=0,act_y=0,dvx=0,dvy=0,wu_lock=false;
let ord=C_NONE,ord_x=0,ord_y=0,ord_tg=-1,ord_uid=0,buf=C_NONE,buf_x=0,buf_y=0,buf_tg=-1,buf_uid=0;
let kl_mv=false,kl_am=0,kl_mx=0,kl_my=0,kl_gr=0,kl_rx=0,kl_ry=0,kl_aa=false,vn_qt=0,vn_wid=0,vn_ws=0,vn_wt=0;
let root_t=0,pull_t=0,pvx=0,pvy=0,imm_t=0,last_cc=-10,sp_cd=0,uid_seq=1,mk_t=0,mk_x=0,mk_y=0,mk_a=0;
let st_kil=0,st_aaf=0,st_aah=0,st_aac=0,st_hop=0,st_skc=0,st_skh=0,st_dod=0,st_cch=0,st_wls=0,st_rnk=0,st_wait=0,st_cw=0,st_elig=0;
let pv_t=-1,pv_h=-1,pv_s=-1,pv_c=-1,pv_q=-1,pv_e=-1,pv_f=-1,ux0=1,uy0=0,ud0=1;

const clx=v=>clamp(v,WALL+PR,aw-WALL-PR),cly=v=>clamp(v,WALL+PR,ah-WALL-PR);
const clip_w=(ox,oy,ux,uy,md)=>{let d=md;if(ux>1e-5)d=min(d,(aw-WALL-ox)/ux);else if(ux<-1e-5)d=min(d,(WALL-ox)/ux);if(uy>1e-5)d=min(d,(ah-WALL-oy)/uy);else if(uy<-1e-5)d=min(d,(WALL-oy)/uy);return max(20,d);};
const edist=i=>hypot(e_x[i]-px,e_y[i]-py)-PR-e_r[i];
const aim=(tx,ty)=>{const dx=tx-px,dy=ty-py,d=hypot(dx,dy);if(d<1){ux0=cos(pang);uy0=sin(pang);ud0=d;}else{ux0=dx/d;uy0=dy/d;ud0=d;}};
const set_mv=(tx,ty,atk)=>{ord=atk?C_ATKM:C_MOVE;ord_x=clx(tx);ord_y=cly(ty);mk_t=0.26;mk_x=ord_x;mk_y=ord_y;mk_a=atk;};
const set_buf=(c,x,y,t)=>{buf=c;buf_x=x;buf_y=y;buf_tg=t;buf_uid=t>=0&&e_on[t]?e_id[t]:0;};
const d_cfg=()=>DIFFS[get_p().difficulty]||DIFFS.ranked,cur_as=()=>cas_on?cas_v:d_cfg().as;
const wu_sec=a=>hero.hk===2?KAL_B+0.75*(0.36/a-KAL_B):(1/a)*hero.wu;
const stop_raf=()=>{if(raf){W0.cancelAnimationFrame(raf);raf=0;}},clr_tm=()=>{if(cd_tm){clearTimeout(cd_tm);cd_tm=0;}};
const add_pts=b=>{score+=round(b*min(1.5,1+combo*0.05));};

function rsz(force){
if(dead)return;
const sr=sh_el.getBoundingClientRect?.(),sw=sh_el.clientWidth||sr?.width||0,ih=W0.innerHeight||0,cr=sw?null:canvas.getBoundingClientRect?.();
const w=round(sw?max(320,sw):(cr?.width||BW)),h=clamp(round(sw?(ih>0?ih-(sr?.top>0?sr.top:204)-20:BH):(cr?.height||BH)),BH,MAX_H);
let nd=min(W0.devicePixelRatio||1,MAX_DPR),cw=max(1,round(w*nd)),ch=max(1,round(h*nd));
if(cw*ch>MAX_PX){nd=sqrt(MAX_PX/max(1,w*h));cw=max(1,floor(w*nd));ch=max(1,floor(h*nd));}
// 尺寸未变早退清pending
if(w===css_w&&h===css_h&&canvas.width===cw&&canvas.height===ch){pend_rsz=false;return;}
if(!force&&phase==="playing"&&!paused){pend_rsz=true;return;}
pend_rsz=false;css_w=w;css_h=h;dpr=cw/w;vsc=min(h/BH,w/MIN_W);wpx_w=w/vsc;wpx_h=h/vsc;aw=wpx_w/GU_PX;ah=wpx_h/GU_PX;
sh_el.style.setProperty("--gc-canvas-h",`${h}px`);canvas.width=cw;canvas.height=ch;
px=clx(px);py=cly(py);draw();
}

function cur_ms(ux,uy){
let s=hero.ms;
if(hero.hk===1)for(let i=0;i<MAX_E;i++)if(e_on[i]){const dx=e_x[i]-px,dy=e_y[i]-py,d=hypot(dx,dy);if(d>1&&d<=1400&&(dx/d)*ux+(dy/d)*uy>0.35){s+=30;break;}}
return s;
}
function walk_to(tx,ty,lim){
const dx=tx-px,dy=ty-py,d=hypot(dx,dy);if(d<=4)return false;
const ux=dx/d,uy=dy/d,sp=cur_ms(ux,uy),mv=min(lim<0?0:lim||d,sp*DT);
px=clx(px+ux*mv);py=cly(py+uy*mv);pang=atan2(uy,ux);vx_p=ux*sp;vy_p=uy*sp;return true;
}
function burst(x,y,n,sp,lf,sz,col){
if(no_mot)return;
for(let k=0;k<n;k++){
const i=pt_i;pt_i=(pt_i+1)%MAX_PT;
const a=(TAU*k)/n+(rnd()-0.5)*0.4,v=sp*(0.6+rnd()*0.5);
pt_on[i]=1;pt_x[i]=x;pt_y[i]=y;pt_vx[i]=cos(a)*v;pt_vy[i]=sin(a)*v;pt_lf[i]=pt_mx[i]=lf;pt_sz[i]=sz;pt_c[i]=col;
}
}

function sync_hud(f){
const tt=round(max(0,DUR-elapsed)*10);
if(f||tt!==pv_t){pv_t=tt;nd_t.nodeValue=`${(tt/10).toFixed(1)}s`;}
if(f||hp!==pv_h){pv_h=hp;nd_h.nodeValue=`${hp} / ${MAX_HP}`;}
if(f||score!==pv_s){pv_s=score;nd_s.nodeValue=String(score);}
if(f||combo!==pv_c){pv_c=combo;nd_c.nodeValue=combo?`${combo} (${min(1.5,1+combo*0.05).toFixed(2)}x)`:"0";}
const qt=sk_q>0.04?round(sk_q*10):0,et=sk_e>0.04?round(sk_e*10):0,ft=fl_cd>0.04?round(fl_cd*10):0;
if(f||qt!==pv_q||et!==pv_e||ft!==pv_f){
pv_q=qt;pv_e=et;pv_f=ft;const fk=get_p().flashKey||"F";
nd_k.nodeValue=`${qt?`${(qt/10).toFixed(1)}s`:"Q就绪"} · ${et?`${(et/10).toFixed(1)}s`:"E就绪"} · ${ft?`${round(ft/10)}s`:`${fk}就绪`}`;
}
}

function hit_enemy_pt(wx,wy){
let b=-1,bd=1e9;
for(let i=0;i<MAX_E;i++)if(e_on[i]){const d=hypot(wx-e_x[i],wy-e_y[i]);if(d<=e_r[i]+24&&d<bd){bd=d;b=i;}}
return b;
}
function near_in_rng(rng,tx,ty){
let b=-1,bd=1e9;
for(let i=0;i<MAX_E;i++)if(e_on[i]&&edist(i)<=rng+1e-3){const d=hypot(e_x[i]-tx,e_y[i]-ty);if(d<bd){bd=d;b=i;}}
return b;
}
function fire_p(kd,ox,oy,vx,vy,r,rem,dmg,tg,uid,fg){
let i=-1;for(let k=0;k<MAX_P;k++)if(!p_on[k]){i=k;break;}
if(i<0)return -1;
p_on[i]=1;p_kd[i]=kd;p_x[i]=ox;p_y[i]=oy;p_vx[i]=vx;p_vy[i]=vy;p_r[i]=r;p_rem[i]=rem;p_dmg[i]=dmg;p_tg[i]=tg;p_tid[i]=uid;p_fg[i]=fg;p_gap[i]=1e9;return i;
}

function hit_dmg(i,dmg,rend){
if(i<0||!e_on[i])return false;
e_hp[i]-=dmg;burst(e_x[i],e_y[i],4,240,0.18,3,1);
if(e_hp[i]>0)return false;
const kx=e_x[i],ky=e_y[i],uid=e_id[i];
e_on[i]=e_sp[i]=e_spt[i]=e_stn[i]=e_krem[i]=0;
if(vn_wid===uid)vn_wid=vn_ws=vn_wt=0;
st_kil++;add_pts(50);if(rend){st_rnk++;add_pts(25);}
burst(kx,ky,8,340,0.26,4,2);sfx(4);return true;
}

function kal_hop(mtx,mty,rtx,rty,from_aa){
if(root_t>0||pull_t>0)return false;
aim(mtx,mty);const ux=ux0,uy=uy0;
let rdx=rtx-px,rdy=rty-py,rd=hypot(rdx,rdy);if(rd<1){rdx=ux;rdy=uy;rd=1;}
const dot=clamp(ux*(rdx/rd)+uy*(rdy/rd),-1,1),dur=(dot>=0?280-114*dot:280+55*dot)/1100;
pang=atan2(uy,ux);act=A_DASH;act_t=act_tot=dur;dvx=ux*1100;dvy=uy*1100;kl_gr=0;
if(from_aa)st_hop++;
return true;
}

function begin_aa(i){
if(i<0||!e_on[i]||aa_cd>0||pull_t>0)return false;
const w=wu_sec(cur_as());
pang=atan2(e_y[i]-py,e_x[i]-px);
act=A_WIND;act_t=act_tot=w;act_tg=i;act_uid=e_id[i];act_x=e_x[i];act_y=e_y[i];
wu_lock=hero.hk===2||vn_qt>0;kl_mv=false;kl_am=0;return true;
}

function cast_q(tx,ty){
if(sk_q>0||pull_t>0)return false;
aim(tx,ty);
if(hero.hk===1){
if(root_t>0)return false;
const sp=500+cur_ms(ux0,uy0),dur=300/sp;
pang=atan2(uy0,ux0);sk_q=hero.qcd;aa_cd=0;vn_qt=3;
act=A_DASH;act_t=act_tot=dur;dvx=ux0*sp;dvy=uy0*sp;ord=C_NONE;sfx(2);return true;
}
pang=atan2(uy0,ux0);sk_q=hero.qcd;st_skc++;
act=A_CAST;act_k=!hero.hk?K_EZQ:K_KLQ;act_t=act_tot=0.25;act_x=tx;act_y=ty;kl_mv=false;kl_am=0;return true;
}

function cast_e(tx,ty){
if(sk_e>0||pull_t>0)return false;
if(!hero.hk){
if(root_t>0)return false;
aim(tx,ty);pang=atan2(uy0,ux0);sk_e=hero.ecd;act=A_CAST;act_k=K_EZE;act_t=act_tot=0.25;act_x=tx;act_y=ty;return true;
}
if(hero.hk===1){
const ti=near_in_rng(550,tx,ty);if(ti<0)return false;
pang=atan2(e_y[ti]-py,e_x[ti]-px);sk_e=hero.ecd;st_skc++;act=A_CAST;act_k=K_VNE;act_t=act_tot=0.25;act_tg=ti;act_uid=e_id[ti];return true;
}
let hit=false,kil=false;
for(let i=0;i<MAX_E;i++)if(e_on[i]&&e_sp[i]>0&&edist(i)<=1100){
hit=true;const st=e_sp[i];e_sp[i]=e_spt[i]=0;
if(hit_dmg(i,hero.eb+hero.es*(st-1),true))kil=true;
}
if(!hit)return false;
st_skc++;st_skh++;combo++;add_pts(25);sk_e=kil?0:hero.ecd;sfx(kil?4:2);return true;
}

function cast_flash(tx,ty){
if(fl_cd>0||root_t>0||pull_t>0)return false;
aim(tx,ty);const dist=ud0<1?FLASH_D:min(ud0,FLASH_D),ox=px,oy=py;
px=clx(px+ux0*dist);py=cly(py+uy0*dist);pang=atan2(uy0,ux0);fl_cd=FLASH_CD;
if(act===A_WIND&&!wu_lock){st_cw+=max(0,act_tot-act_t);act=A_IDLE;st_aac++;}
burst(ox,oy,6,250,0.2,3.6,2);burst(px,py,6,210,0.2,3.2,2);sfx(5);return true;
}

function cmd_in(cmd,tx,ty,ti){
if(phase!=="playing"||paused||res_cd>0)return;
if(cmd===C_E&&hero.hk===2&&(act===A_IDLE||act===A_WIND)){cast_e(tx,ty);return;}
const is_km=cmd===C_MOVE||(cmd===C_ATKM&&near_in_rng(hero.rng,tx,ty)<0);
if(act===A_CAST||act===A_DASH){
set_buf(cmd,tx,ty,ti);
if(act===A_CAST&&act_k===K_KLQ){if(is_km){kl_mv=true;kl_am=cmd===C_ATKM?1:0;kl_mx=tx;kl_my=ty;}else kl_mv=false;}
return;
}
if(act===A_WIND){
if(hero.hk===2){
if(is_km){kl_mv=true;kl_am=cmd===C_ATKM?1:0;kl_mx=tx;kl_my=ty;}else kl_mv=false;
set_buf(cmd,tx,ty,ti);return;
}
if(wu_lock){set_buf(cmd,tx,ty,ti);return;}
if((cmd===C_ATKT&&ti===act_tg)||(cmd===C_ATKM&&near_in_rng(hero.rng,tx,ty)===act_tg))return;
st_cw+=max(0,act_tot-act_t);act=A_IDLE;st_aac++;
}
if(hero.hk===2&&kl_gr>0&&is_km){
set_mv(tx,ty,cmd===C_ATKM?1:0);if(kal_hop(ord_x,ord_y,kl_rx,kl_ry,kl_aa))return;
}
exec_cmd(cmd,tx,ty,ti);
}

function exec_cmd(cmd,tx,ty,ti){
if(cmd===C_STOP){ord=buf=C_NONE;return;}
if(cmd===C_Q){cast_q(tx,ty);return;}
if(cmd===C_E){cast_e(tx,ty);return;}
if(cmd===C_MOVE){set_mv(tx,ty,0);return;}
if(cmd===C_ATKT){
if(ti<0||!e_on[ti])return;
ord=C_ATKT;ord_tg=ti;ord_uid=e_id[ti];
if(edist(ti)<=hero.rng+1e-3&&aa_cd<=0&&act===A_IDLE)begin_aa(ti);
return;
}
if(cmd===C_ATKM){
const hi=near_in_rng(hero.rng,tx,ty);
if(hi>=0){ord=C_ATKT;ord_tg=hi;ord_uid=e_id[hi];if(aa_cd<=0&&act===A_IDLE)begin_aa(hi);}
else set_mv(tx,ty,1);
}
}
function flush_buf(){
if(buf===C_NONE)return;
const c=buf,bx=buf_x,by=buf_y,bt=buf_tg>=0&&e_on[buf_tg]&&e_id[buf_tg]===buf_uid?buf_tg:-1;
buf=C_NONE;exec_cmd(c,bx,by,bt);
}

function finish_aa(){
aa_cd=max(0.02,1/cur_as()-act_tot);st_aaf++;
const ti=act_tg>=0&&e_on[act_tg]&&e_id[act_tg]===act_uid?act_tg:-1,tx=ti>=0?e_x[ti]:act_x,ty=ti>=0?e_y[ti]:act_y;
let dmg=hero.ad,emp=0;
if(hero.hk===1&&vn_qt>0){dmg+=hero.qb;vn_qt=0;emp=1;}
if(ti>=0){aim(tx,ty);if(fire_p(P_AA,px,py,ux0*hero.aspd,uy0*hero.aspd,16,3000,dmg,ti,act_uid,emp)<0)on_aa_land(ti,dmg,emp);}
act=A_IDLE;
if(hero.hk===2){
if(kl_mv){const mx0=kl_mx,my0=kl_my,am=kl_am;kl_mv=false;buf=C_NONE;set_mv(mx0,my0,am);if(kal_hop(ord_x,ord_y,tx,ty,true))return;}
kl_gr=0.1;kl_rx=tx;kl_ry=ty;kl_aa=true;
}
flush_buf();
}

function on_aa_land(ti,dmg){
if(ti<0||!e_on[ti])return;
st_aah++;combo++;add_pts(10);
let tot=dmg;
if(hero.hk===1){
const uid=e_id[ti];vn_ws=vn_wid===uid?vn_ws+1:1;vn_wid=uid;vn_wt=3.5;
if(vn_ws>=3){tot+=hero.wb;vn_ws=0;burst(e_x[ti],e_y[ti],6,280,0.2,3.6,2);}
}else if(hero.hk===2){if(e_sp[ti]<254)e_sp[ti]++;e_spt[ti]=4;}
sfx(1);hit_dmg(ti,tot,false);
}

function finish_cast(){
const k=act_k,tx=act_x,ty=act_y;act=A_IDLE;
if(k===K_EZQ||k===K_KLQ){
aim(tx,ty);const ez=k===K_EZQ,sp=ez?2000:2400;
fire_p(ez?P_EZQ:P_KLQ,px,py,ux0*sp,uy0*sp,ez?60:40,clip_w(px,py,ux0,uy0,1200),hero.qd,-1,0,0);sfx(2);
if(!ez&&kl_mv){const mx0=kl_mx,my0=kl_my,am=kl_am;kl_mv=false;buf=C_NONE;set_mv(mx0,my0,am);if(kal_hop(ord_x,ord_y,tx,ty,false))return;}
}else if(k===K_EZE){
aim(tx,ty);const dist=ud0<1?475:min(ud0,475),ox=px,oy=py;
px=clx(px+ux0*dist);py=cly(py+uy0*dist);burst(ox,oy,5,210,0.18,3,2);
let ni=-1,nd=750;
for(let i=0;i<MAX_E;i++)if(e_on[i]){const ed=edist(i);if(ed<=nd){nd=ed;ni=i;}}
if(ni>=0){st_skc++;aim(e_x[ni],e_y[ni]);fire_p(P_EZE,px,py,ux0*2000,uy0*2000,18,2400,hero.ed,ni,e_id[ni],0);}
sfx(2);
}else if(k===K_VNE){
const ti=act_tg;
if(ti>=0&&e_on[ti]&&e_id[ti]===act_uid){aim(e_x[ti],e_y[ti]);fire_p(P_VNE,px,py,ux0*2200,uy0*2200,20,2600,hero.ed,ti,act_uid,0);}
sfx(2);
}
flush_buf();
}

function spawn_e(et){
let s=-1;for(let i=0;i<MAX_E;i++)if(!e_on[i]){s=i;break;}
if(s<0)return -1;
const r=E_RAD[et],x0=WALL+r+8,x1=aw-WALL-r-8,y0=WALL+r+8,y1=ah-WALL-r-8;
let bx=x1,by=y1,bd=-1;
for(let k=0;k<12;k++){
const sd=k%4,fr=(k*0.37+rnd()*0.25)%1,cx=sd===2?x0:sd===3?x1:x0+fr*(x1-x0),cy=sd===0?y0:sd===1?y1:y0+fr*(y1-y0),d=hypot(cx-px,cy-py);
if(d>bd){bd=d;bx=cx;by=cy;}
}
const hb=et===E_MEL?210:et===E_BLZ?290:255;
e_on[s]=1;e_tp[s]=et;e_x[s]=bx;e_y[s]=by;e_r[s]=r;e_hp[s]=e_mhp[s]=hb;
e_ang[s]=atan2(py-by,px-bx);e_cd[s]=et===E_MEL?0.2:1.1+rnd()*0.6;
e_cast[s]=e_stn[s]=e_krem[s]=e_sp[s]=e_spt[s]=0;e_frz[s]=bd<700?0.8:0.22;e_id[s]=uid_seq++;
need_e_img(et);return s;
}

function step_waves(dt){
need_e_img(E_MEL);
let cm=0,cb=0,cg=0,tot=0;
for(let i=0;i<MAX_E;i++)if(e_on[i]){tot++;if(e_tp[i]===E_MEL)cm++;else if(e_tp[i]===E_BLZ)cb++;else cg++;}
const wb=elapsed>=15&&elapsed<35||elapsed>=50?1:0,wg=elapsed>=35?1:0,wm=elapsed>=35?3:2;
if(wb)need_e_img(E_BLZ);else if(!cb&&e_imgs[E_BLZ]){drop_img(e_imgs[E_BLZ]);e_imgs[E_BLZ]=null;}
if(wg)need_e_img(E_MRG);
sp_cd-=dt;if(sp_cd>0)return;
if(!wb&&wg&&cb>0)for(let i=0;i<MAX_E;i++)if(e_on[i]&&e_tp[i]===E_BLZ&&e_cast[i]<=0&&e_hp[i]>=e_mhp[i]*0.85){e_on[i]=0;cb--;tot--;break;}
if(tot>=MAX_E)return;
if(cb<wb){spawn_e(E_BLZ);sp_cd=0.7;}
else if(cg<wg){spawn_e(E_MRG);sp_cd=0.7;}
else if(cm<wm){spawn_e(E_MEL);sp_cd=wg?0.85:1.15;}
}

function hurt_player(){
hp=max(0,hp-1);combo=0;burst(px,py,9,300,0.24,4,0);sfx(3);
if(hp<=0)settle();
}

function step(dt,no_sp){
if(phase!=="playing")return;
elapsed+=dt;if(elapsed>=DUR-1e-5){elapsed=DUR;settle();return;}
aa_cd=dec(aa_cd,dt);sk_q=dec(sk_q,dt);sk_e=dec(sk_e,dt);fl_cd=dec(fl_cd,dt);
vn_qt=dec(vn_qt,dt);kl_gr=dec(kl_gr,dt);mk_t=dec(mk_t,dt);imm_t=dec(imm_t,dt);
if(vn_wt>0){vn_wt-=dt;if(vn_wt<=0)vn_wt=vn_wid=vn_ws=0;}
if(root_t>0){root_t-=dt;if(root_t<=0){root_t=0;imm_t=max(imm_t,0.8);}}
if(pull_t>0){pull_t-=dt;px=clx(px+pvx*dt);py=cly(py+pvy*dt);if(pull_t<=0){pull_t=0;imm_t=max(imm_t,0.8);}}
if(!no_sp)step_waves(dt);

if(pull_t<=0&&root_t<=0&&act!==A_CAST&&act!==A_DASH&&near_in_rng(hero.rng,px,py)>=0){
st_elig+=dt;if(aa_cd<=0&&act===A_IDLE)st_wait+=dt;
}

vx_p=vy_p=0;
if(pull_t<=0){
if(act===A_WIND){act_t-=dt;if(act_t<=0)finish_aa();}
else if(act===A_CAST){act_t-=dt;if(act_t<=0)finish_cast();}
else if(act===A_DASH){
const st=min(dt,act_t),ox=px,oy=py;
px=clx(px+dvx*st);py=cly(py+dvy*st);vx_p=(px-ox)/dt;vy_p=(py-oy)/dt;act_t-=dt;
if(act_t<=0){act=A_IDLE;flush_buf();}
}
if(act===A_IDLE){
if(ord===C_ATKT){
const ti=ord_tg;
if(ti<0||!e_on[ti]||e_id[ti]!==ord_uid)ord=C_NONE;
else{const ed=edist(ti);if(ed<=hero.rng+1e-3){if(aa_cd<=0)begin_aa(ti);}else if(root_t<=0)walk_to(e_x[ti],e_y[ti],ed-hero.rng+2);}
}else if(ord===C_ATKM){
const hi=near_in_rng(hero.rng,ord_x,ord_y);
if(hi>=0){if(aa_cd<=0){ord=C_ATKT;ord_tg=hi;ord_uid=e_id[hi];begin_aa(hi);}}
else if(root_t<=0&&!walk_to(ord_x,ord_y,0))ord=C_NONE;
}else if(ord===C_MOVE&&root_t<=0&&!walk_to(ord_x,ord_y,0))ord=C_NONE;
}
}

const dc=d_cfg();
for(let i=0;i<MAX_E;i++){
if(!e_on[i])continue;
const r=e_r[i],x0=WALL+r,x1=aw-WALL-r,y0=WALL+r,y1=ah-WALL-r;
if(e_sp[i]>0){e_spt[i]-=dt;if(e_spt[i]<=0)e_sp[i]=e_spt[i]=0;}
if(e_krem[i]>0){
const ks=hypot(e_kvx[i],e_kvy[i]),sk=min(e_krem[i],ks*dt),nx=e_x[i]+(e_kvx[i]/max(1,ks))*sk,ny=e_y[i]+(e_kvy[i]/max(1,ks))*sk;
e_krem[i]-=sk;
if(nx<=x0+0.5||nx>=x1-0.5||ny<=y0+0.5||ny>=y1-0.5){
e_x[i]=clamp(nx,x0,x1);e_y[i]=clamp(ny,y0,y1);e_krem[i]=e_cast[i]=0;e_stn[i]=1.5;
st_wls++;add_pts(25);sfx(4);hit_dmg(i,hero.wlb||96,false);continue;
}
e_x[i]=nx;e_y[i]=ny;continue;
}
if(e_frz[i]>0){e_frz[i]=dec(e_frz[i],dt);continue;}
if(e_stn[i]>0){e_stn[i]=dec(e_stn[i],dt);continue;}
e_cd[i]=dec(e_cd[i],dt);
const dx=px-e_x[i],dy=py-e_y[i],d=hypot(dx,dy),ed=d-PR-r,et=e_tp[i];
let ms_e=0;
if(et===E_MEL){
if(e_cast[i]>0){
e_cast[i]-=dt;if(e_cast[i]<=0){e_cast[i]=0;e_cd[i]=0.85;if(ed<=95){hurt_player();if(phase!=="playing")return;}}
}else if(ed<=68&&e_cd[i]<=0){e_ang[i]=atan2(dy,dx);e_cast[i]=0.35;}
else ms_e=dc.ems;
}else{
const pd=et===E_BLZ?720:800,mr=et===E_BLZ?1080:1300,ps=et===E_BLZ?1800:1200;
if(e_cast[i]>0){
e_cast[i]-=dt;
if(e_cast[i]<=0){
e_cast[i]=0;e_cd[i]=dc.ccd;last_cc=elapsed;
fire_p(et===E_BLZ?P_BLZ:P_MRG,e_x[i],e_y[i],e_ax[i]*ps,e_ay[i]*ps,70,clip_w(e_x[i],e_y[i],e_ax[i],e_ay[i],mr),0,i,0,0);
}
}else{
if(d>1){e_ang[i]=atan2(dy,dx);ms_e=d>pd+60?dc.ems*0.78:d<pd-90?-dc.ems*0.55:0;}
if(e_cd[i]<=0&&d<=mr*0.96&&elapsed-last_cc>=0.65){
const ft=(d/ps)*dc.lead,fa=atan2(cly(py+vy_p*ft)-e_y[i],clx(px+vx_p*ft)-e_x[i])+(rnd()*2-1)*dc.err;
e_ax[i]=cos(fa);e_ay[i]=sin(fa);e_ang[i]=fa;e_cast[i]=0.25;last_cc=elapsed;
}
}
}
if(ms_e&&d>1){const ux=dx/d,uy=dy/d;if(ms_e>0)e_ang[i]=atan2(uy,ux);e_x[i]=clamp(e_x[i]+ux*ms_e*dt,x0,x1);e_y[i]=clamp(e_y[i]+uy*ms_e*dt,y0,y1);}
}

for(let i=0;i<MAX_P;i++){
if(!p_on[i])continue;
const pk=p_kd[i];
if(pk===P_AA||pk===P_EZE||pk===P_VNE){
const ti=p_tg[i];
if(ti<0||!e_on[ti]||e_id[ti]!==p_tid[i]){p_on[i]=0;continue;}
const sp=hypot(p_vx[i],p_vy[i]),dx=e_x[ti]-p_x[i],dy=e_y[ti]-p_y[i],d=hypot(dx,dy),sd=sp*dt;
if(d<=sd+e_r[ti]*0.45){
p_on[i]=0;
if(pk===P_AA)on_aa_land(ti,p_dmg[i],p_fg[i]);
else if(pk===P_EZE){st_skh++;combo++;add_pts(25);hit_dmg(ti,p_dmg[i],false);}
else{
st_skh++;combo++;add_pts(25);
let kx=e_x[ti]-px,ky=e_y[ti]-py,kd=hypot(kx,ky);if(kd<1){kx=p_vx[i];ky=p_vy[i];kd=max(1,hypot(kx,ky));}
if(!hit_dmg(ti,p_dmg[i],false)){e_kvx[ti]=(kx/kd)*2200;e_kvy[ti]=(ky/kd)*2200;e_krem[ti]=475;e_cast[ti]=0;}
}
}else{p_x[i]+=(dx/d)*sd;p_y[i]+=(dy/d)*sd;p_vx[i]=(dx/d)*sp;p_vy[i]=(dy/d)*sp;}
continue;
}
const x0=p_x[i],y0=p_y[i],sp=hypot(p_vx[i],p_vy[i]),sd=min(p_rem[i],sp*dt),ux=p_vx[i]/max(1,sp),uy=p_vy[i]/max(1,sp);
const x1=x0+ux*sd,y1=y0+uy*sd;p_x[i]=x1;p_y[i]=y1;p_rem[i]-=sd;
if(pk===P_EZQ||pk===P_KLQ){
let hi=-1,bt=2;
for(let ei=0;ei<MAX_E;ei++)if(e_on[ei]){const rs=p_r[i]+e_r[ei];if(seg_d2(e_x[ei],e_y[ei],x0,y0,x1,y1)<=rs*rs&&seg_t<bt){bt=seg_t;hi=ei;}}
if(hi>=0){
p_on[i]=0;st_skh++;combo++;add_pts(25);
if(pk===P_EZQ){sk_q=max(0,sk_q-1.5);sk_e=max(0,sk_e-1.5);}else{if(e_sp[hi]<254)e_sp[hi]++;e_spt[hi]=4;}
sfx(2);hit_dmg(hi,p_dmg[i],false);continue;
}
if(p_rem[i]<=0.5)p_on[i]=0;
}else{
const gap=sqrt(seg_d2(px,py,x0,y0,x1,y1))-PR-p_r[i];
if(gap<p_gap[i])p_gap[i]=gap;
if(gap<=0){
p_on[i]=0;
if(imm_t<=0&&pull_t<=0&&root_t<=0){
st_cch++;
if(pk===P_BLZ){
const se=p_tg[i],tx=se>=0&&e_on[se]?e_x[se]:x0,ty=se>=0&&e_on[se]?e_y[se]:y0,dx=tx-px,dy=ty-py,d=hypot(dx,dy),pd=max(0,d-PR-75);
act=A_IDLE;ord=C_NONE;
if(pd>10&&d>1){pull_t=0.35;pvx=((dx/d)*pd)/0.35;pvy=((dy/d)*pd)/0.35;}else imm_t=0.8;
}else{root_t=1.2;if(act===A_DASH||(act===A_CAST&&act_k===K_EZE))act=A_IDLE;}
hurt_player();if(phase!=="playing")return;
}
continue;
}
if(p_rem[i]<=0.5){p_on[i]=0;if(p_gap[i]<=80){st_dod++;combo++;add_pts(30);}}
}
}

for(let i=0;i<MAX_PT;i++)if(pt_on[i]){pt_lf[i]-=dt;if(pt_lf[i]<=0)pt_on[i]=0;else{pt_x[i]+=pt_vx[i]*dt;pt_y[i]+=pt_vy[i]*dt;}}
}

function f_rect(x,y,w,h,fl){c2d.fillStyle=fl;c2d.fillRect(x,y,w,h);}
function draw(){
if(!c2d)return;
const c=c2d;c.clearRect(0,0,canvas.width,canvas.height);
c.save();c.scale(dpr*vsc*GU_PX,dpr*vsc*GU_PX);
c.strokeStyle=c_pri;c.lineWidth=4/GU_PX;c.strokeRect(WALL,WALL,aw-WALL*2,ah-WALL*2);
if(mk_t>0){c.globalAlpha=mk_t/0.26;arc(c,mk_x,mk_y,26*(1.2-mk_t),null,mk_a?c_bad:c_ok,4);c.globalAlpha=1;}
arc(c,px,py,hero.rng+PR,null,lt_mode?"rgba(28,48,72,0.13)":"rgba(240,190,92,0.12)",3);

for(let i=0;i<MAX_E;i++){
if(!e_on[i])continue;
const ex=e_x[i],ey=e_y[i],er=e_r[i],et=e_tp[i];
if(e_frz[i]>0)arc(c,ex,ey,er+18,null,c_gold,4);
if(e_cast[i]>0){
if(et===E_MEL)arc(c,ex,ey,er+48,C_RD,c_bad,4);
else{arc(c,ex,ey,er+22*(1-e_cast[i]/0.25)+8,et===E_BLZ?C_GD:C_PU,c_bad,5);seg(c,ex,ey,ex+e_ax[i]*(er+135),ey+e_ay[i]*(er+135),c_bad,7);}
}
token(c,ex,ey,er,E_BG[et],e_stn[i]>0?c_gold:c_bad,e_imgs[et],E_CH[et],e_ang[i]);
const bw=er*1.8,bx0=ex-bw*0.5,by0=ey-er-24;
f_rect(bx0,by0,bw,10,C_DK);
f_rect(bx0,by0,bw*clamp(e_hp[i]/e_mhp[i],0,1),10,e_stn[i]>0?c_gold:c_bad);
if(hero.hk===1&&vn_wid===e_id[i]&&vn_ws>0)for(let s=0;s<2;s++)arc(c,ex-16+s*32,ey+er+18,8,s<vn_ws?c_gold:null,c_gold,3);
if(hero.hk===2&&e_sp[i]>0){const cnt=min(6,e_sp[i]),sx=ex-(cnt-1)*8;for(let s=0;s<cnt;s++)seg(c,sx+s*16,by0-6,sx+s*16,by0-24,c_ok,5);}
}

for(let i=0;i<MAX_P;i++){
if(!p_on[i])continue;
const pk=p_kd[i],x=p_x[i],y=p_y[i],sp=max(1,hypot(p_vx[i],p_vy[i])),ux=p_vx[i]/sp,uy=p_vy[i]/sp,sg=P_SEG[pk];
if(sg)seg(c,x-ux*sg[0],y-uy*sg[0],x+ux*sg[1],y+uy*sg[1],pk===P_KLQ||(pk===P_AA&&p_fg[i])?c_ok:c_gold,sg[2]);
else if(pk===P_EZE||pk===P_VNE)arc(c,x,y,18,c_gold,c_pri,3);
else if(pk===P_BLZ){const se=p_tg[i];if(se>=0&&e_on[se])seg(c,e_x[se],e_y[se],x,y,C_GD,10);arc(c,x,y,p_r[i]*0.65,C_RD,c_bad,6);}
else arc(c,x,y,p_r[i]*0.72,C_PU,c_bad,6);
}

if(root_t>0)arc(c,px,py,PR+14,C_PU,c_bad,5);
else if(vn_qt>0)arc(c,px,py,PR+12,null,c_ok,4);
token(c,px,py,PR,"rgb(20 52 74)",c_gold,h_img,hero.ch,pang);

const bx=px-44,by=py+PR+16,iv=1/cur_as(),r=act===A_WIND?clamp(1-act_t/max(0.01,act_tot),0,1):aa_cd>0?clamp(1-aa_cd/max(0.01,iv),0,1):1;
f_rect(bx,by,88,6,lt_mode?"rgba(24,32,44,0.24)":C_DK);
f_rect(bx,by,88*r,6,r>=0.999?c_ok:c_gold);

for(let i=0;i<MAX_PT;i++)if(pt_on[i]){
c.globalAlpha=clamp(pt_lf[i]/pt_mx[i],0,1);
arc(c,pt_x[i],pt_y[i],pt_sz[i]/GU_PX,pt_c[i]===0?c_bad:pt_c[i]===2?c_ok:c_gold);
}
c.globalAlpha=1;c.restore();
}

const tip_of=(ry,dl,sk,dd,hr)=>
hp<=0&&st_cch>=2?"留意机械臂与暗影禁锢起手动作，及时侧向走位躲控。"
:hp<=0?"近战逼近时提前拉扯，善用位移与闪现保持距离。"
:hero.hk!==2&&st_aac>=3?"平A前摇未完就移动了，等弹道出手再接走位。"
:hero.hk===2&&st_aaf>=4&&hr<65?"普攻或Q前摇中输入移动指令，稳定触发被动跳跃。"
:ry<68||dl>240?"射程内有目标时普攻空转偏多，就绪条满立即出手。"
:st_skc>=3&&sk<50?"施放技能前顺敌人移动方向微调鼠标，提高命中率。"
:st_cch>0&&dd<65?"弹道飞行时保持小幅横向走位，减少吃控断连击。"
:"走A节奏与走位拉扯稳定，可挑战更高难度或攻速。";

function settle(){
if(phase==="settled")return;
phase="settled";stop_raf();clr_tm();sync_hud(true);draw();
const iv=1/cur_as(),opp=st_aaf+(st_wait+st_cw)/max(0.05,iv),ry=opp>0.2?min(100,round((st_aaf/opp)*100)):0;
const dl=st_aaf>0?round((st_wait*1000)/st_aaf):0,sk=st_skc>0?round((st_skh/st_skc)*100):0;
const ct=st_dod+st_cch,dd=ct>0?round((st_dod/ct)*100):100,hr=st_aaf>0?round((st_hop/st_aaf)*100):0,gr=grade_of(score,hp>0&&elapsed>=DUR);
if(!cas_on){
const p=get_p(),rk=`${hero.id}_${d_cfg().key}`,pr=p.kite.records[rk]||[0,"",0];
p.kite.hero=hero.id;p.kite.records[rk]=[max(pr[0]|0,score),"DCBAS".indexOf(gr)>"DCBAS".indexOf(pr[1]||"")?gr:(pr[1]||gr),(pr[2]|0)+1];
save_p();
}
const ex=hero.hk===2?`平A后跳跃率 ${st_aaf?`${hr}%`:"—"}`:`取消平A次数 ${st_aac}`;
card_el.innerHTML=`<strong data-kt-grade="${gr}">评级 ${gr} · ${score} 分</strong><p>击杀 ${st_kil} · 平A节奏效率 ${ry}% · 平A平均延迟 ${dl} ms</p><p>技能命中率 ${rate_s(st_skh,st_skc)} · 躲避率 ${ct?`${dd}%`:"—"} · ${ex}</p><p data-kt-tip>${esc(tip_of(ry,dl,sk,dd,hr))}</p><div class="gc-group">${btn("gc-btn gc-btn-primary","data-kt-again","再来一局 / Enter")}${btn("gc-btn","data-kt-lobby","返回大厅")}</div>`;
ov_el.hidden=false;
}

function start_round(no_sp){
if(dead)return;
if(no_sp)stop_raf();
clr_tm();rsz(true);sync_pal();
for(const a of clr_pools)a.fill(0);
pt_i=res_cd=elapsed=acc=last_ms=draw_ms=score=combo=vx_p=vy_p=0;
aa_cd=sk_q=sk_e=fl_cd=act=act_t=act_tot=ord=buf=kl_am=kl_gr=vn_qt=vn_wid=vn_ws=vn_wt=root_t=pull_t=imm_t=mk_t=0;
st_kil=st_aaf=st_aah=st_aac=st_hop=st_skc=st_skh=st_dod=st_cch=st_wls=st_rnk=st_wait=st_cw=st_elig=0;
phase="playing";paused=wu_lock=kl_mv=false;px=aw*0.42;py=ah*0.5;pang=0;mx=px+220;my=py;hp=MAX_HP;last_cc=-10;sp_cd=0.15;
ov_el.hidden=true;
if(!no_sp){spawn_e(E_MEL);spawn_e(E_MEL);}
sync_hud(true);draw();
if(!no_sp){last_ms=performance.now();if(!raf)raf=W0.requestAnimationFrame(tick);}
}

function switch_hero(id,no_sp){
if(!HEROES[id])return;
hero=HEROES[id];get_p().kite.hero=id;save_p();
for(const b of $$("[data-kt-hero]"))set_on(b,b.dataset.ktHero===id);
sync_h_img();start_round(no_sp);
}

function pause(){
if(dead||phase!=="playing"||(paused&&!res_cd))return;
paused=true;res_cd=0;stop_raf();clr_tm();try{audio?.suspend?.();}catch(_){}
card_el.innerHTML=`<strong>已暂停</strong><div class="gc-group">${btn("gc-btn gc-btn-primary","data-kt-resume","继续 / Enter")}${btn("gc-btn","data-kt-lobby","返回大厅")}</div>`;
ov_el.hidden=false;
}
function resume_3s(){
if(dead||phase!=="playing"||!paused||res_cd>0)return;
res_cd=3;
const step_c=()=>{
if(dead||phase!=="playing"||!paused)return;
if(res_cd<=0){paused=false;ov_el.hidden=true;get_aud();last_ms=performance.now();acc=0;if(!raf)raf=W0.requestAnimationFrame(tick);return;}
card_el.innerHTML=`<strong data-kt-cd="${res_cd}">${res_cd}</strong>`;ov_el.hidden=false;
cd_tm=setTimeout(()=>{cd_tm=0;res_cd--;step_c();},1000);
};
step_c();
}

function tick(now){
raf=0;if(dead||paused||phase!=="playing")return;
const raw=last_ms>0?(now-last_ms)/1000:DT;last_ms=now;
acc+=min(MAX_ACC,max(0,raw));
while(acc+1e-7>=DT&&phase==="playing"){step(DT,false);acc-=DT;}
if(acc<0)acc=0;
if(phase!=="playing")return;
sync_hud(false);
if(draw_ms===0||now-draw_ms>=DRAW_GAP){draw_ms=now;draw();}
if(!dead&&!paused&&phase==="playing")raf=W0.requestAnimationFrame(tick);
}

function set_m(e){
const r=canvas.getBoundingClientRect?.(),w=r?.width||css_w,h=r?.height||css_h;
mx=clamp((w>0?((e.clientX-(r?.left||0))/w)*wpx_w:wpx_w*0.5)/GU_PX,0,aw);
my=clamp((h>0?((e.clientY-(r?.top||0))/h)*wpx_h:wpx_h*0.5)/GU_PX,0,ah);
}

const KEY_CMDS={A:C_ATKM,S:C_STOP,Q:C_Q,E:C_E};
bind(canvas,"contextmenu",e=>e.preventDefault());
bind(canvas,"mousemove",e=>{if(!dead)set_m(e);});
bind(canvas,"mousedown",e=>{
if(dead)return;set_m(e);
if(e.button===2){e.preventDefault();if(phase!=="playing"||paused||res_cd>0)return;get_aud();const hi=hit_enemy_pt(mx,my);cmd_in(hi>=0?C_ATKT:C_MOVE,mx,my,hi);}
});
bind(W0,"keydown",e=>{
if(dead||e.repeat||is_field(e.target)||is_field(D0.activeElement))return;
const k=(String(e.code||"").replace(/^Key/,"")||String(e.key||"")).toUpperCase();
if(k==="ENTER"){
if(phase==="settled"){e.preventDefault();start_round(false);}
else if(paused&&res_cd===0){e.preventDefault();resume_3s();}
return;
}
if(phase!=="playing"||paused||res_cd>0)return;
if(KEY_CMDS[k]){e.preventDefault();if(k!=="S")get_aud();cmd_in(KEY_CMDS[k],mx,my,-1);}
else if((k==="D"||k==="F")&&k===(get_p().flashKey||"F")){e.preventDefault();get_aud();cast_flash(mx,my);}
});
bind(D0,"visibilitychange",()=>{if(D0.hidden)pause();});
bind(W0,"blur",()=>pause());
bind(W0,"resize",()=>rsz(false));
if(typeof W0.ResizeObserver==="function"){const ro=new W0.ResizeObserver(()=>rsz(false));ro.observe(sh_el);offs.push(()=>ro.disconnect());}
bind(cas_in,"input",()=>{cas_v=clamp(round(parseFloat(cas_in.value||"1.5")*10)/10,0.7,2.5);cas_txt.textContent=cas_v.toFixed(1);cas_in.blur?.();});
bind(host,"click",e=>{
const t=e.target instanceof Element?e.target:null;if(!t)return;
const hb=t.closest("[data-kt-hero]"),db=t.closest("[data-kt-diff]");
if(t.closest("[data-kt-lobby]"))ctx.open_lobby();
else if(t.closest("[data-kt-again]"))start_round(false);
else if(t.closest("[data-kt-resume]"))resume_3s();
else if(hb&&HEROES[hb.dataset.ktHero])switch_hero(hb.dataset.ktHero,false);
else if(db&&DIFFS[db.dataset.ktDiff]){const p=get_p();p.difficulty=db.dataset.ktDiff;save_p();for(const b of $$("[data-kt-diff]"))set_on(b,b.dataset.ktDiff===p.difficulty);start_round(false);}
else if(t.closest("[data-kt-cas]")){cas_on=!cas_on;set_on(cas_btn,cas_on);cas_box.hidden=!cas_on;start_round(false);}
});

const cnt_on=a=>{let n=0;for(let i=0;i<a.length;i++)n+=a[i];return n;};
const snap_e=i=>(i>=0&&e_on[i]?{idx:i,type:e_tp[i],x:e_x[i],y:e_y[i],r:e_r[i],hp:e_hp[i],stun:e_stn[i],spears:e_sp[i],cast:e_cast[i],freeze:e_frz[i]}:null);
sync_h_img();start_round(false);
return{
sync(){sync_pal();sync_hud(true);draw();},
destroy(){
if(dead)return;dead=true;paused=true;stop_raf();clr_tm();
for(const off of offs)off();offs.length=0;
for(const a of clr_pools)a.fill(0);
if(audio){try{audio.close?.();}catch(_){}audio=null;}
drop_img(h_img);h_img=null;
for(let i=0;i<e_imgs.length;i++){drop_img(e_imgs[i]);e_imgs[i]=null;}
for(const im of $$("img"))drop_img(im);
canvas.width=canvas.height=0;canvas.remove();host.replaceChildren();
mount_kite.unload();
},
get_state:()=>({
destroyed:dead,phase,paused,resume_cd:res_cd,hero:hero.id,difficulty:d_cfg().key,custom_as_on:cas_on,atk_speed:cur_as(),elapsed,hp,score,combo,
player:{x:px,y:py,r:PR,range:hero.rng,act,act_t,aa_cd,q_cd:sk_q,e_cd:sk_e,flash_cd:fl_cd,root_t,pull_t,imm_t,vn_qt,vn_ws},
arena:{w_px:css_w,h_px:css_h,cw:canvas.width,ch:canvas.height,dpr,aw,ah,wall:WALL},
stats:{kills:st_kil,aaf:st_aaf,aah:st_aah,aac:st_aac,hops:st_hop,skc:st_skc,skh:st_skh,dod:st_dod,cch:st_cch,wls:st_wls,rnk:st_rnk},
counts:{enemies:cnt_on(e_on),projs:cnt_on(p_on),parts:cnt_on(pt_on),listeners:offs.length,e_imgs:e_imgs.filter(Boolean).length,h_img:Boolean(h_img?.src)},
raf_active:raf!==0,timer_active:cd_tm!==0,audio_active:audio!==null,
}),
test_api:{
set_seed(s){seeded=true;rng_s=s>>>0;},
reset:(hid,no_sp)=>switch_hero(hid||hero.id,Boolean(no_sp)),
set_pos(nx,ny){px=nx;py=ny;},
set_mouse(nx,ny){mx=nx;my=ny;},
spawn_e(et,ex,ey,chp){const i=spawn_e(et);if(i>=0){if(ex!=null)e_x[i]=ex;if(ey!=null)e_y[i]=ey;if(chp!=null)e_hp[i]=e_mhp[i]=chp;e_frz[i]=0;}return i;},
enemy:snap_e,
enemies:()=>Array.from({length:MAX_E},(_,i)=>snap_e(i)).filter(Boolean),
cc_projs:()=>Array.from({length:MAX_P},(_,i)=>p_on[i]&&p_kd[i]>=P_BLZ?{x:p_x[i],y:p_y[i],vx:p_vx[i],vy:p_vy[i],r:p_r[i]}:null).filter(Boolean),
cmd(c,tx,ty,i=-1){if(tx!=null){mx=tx;my=ty;}else if(i>=0&&e_on[i]){mx=e_x[i];my=e_y[i];}cmd_in(c,mx,my,i);},
flash(tx,ty){mx=tx;my=ty;return cast_flash(tx,ty);},
steps(n,no_sp){for(let k=0;k<n&&phase==="playing";k++)step(DT,Boolean(no_sp));sync_hud(false);},
frame:ms=>tick(ms),
draw:()=>draw(),
},
};
}
mount_kite.unload=()=>{if(scr){if(W0.deepLegendsKiteMount===mount_kite)W0.deepLegendsKiteMount=null;scr.remove();scr=null;}};
W0.deepLegendsKiteMount=mount_kite;
W0.deepLegendsSections?.register?.("game-center-kite",Boolean);
})();

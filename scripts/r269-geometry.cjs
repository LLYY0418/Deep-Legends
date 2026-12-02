'use strict';
const {cleanupChromeTest}=require('./chrome-test-cleanup.cjs');
const {launchChrome}=require('./chrome-test-launcher.cjs');
// R322 intentionally changed the narrow match tracks. Keep that layout pinned for later comparisons.
const geometryReference = "5939a013f19deaa991ffd0cee54fff75f652f906";
const fs=require('node:fs'),path=require('node:path'),os=require('node:os'),assert=require('node:assert/strict'),{execFileSync,spawn}=require('node:child_process');
function chromeClosed(chrome){return new Promise(resolve=>chrome.once('close',resolve));}
async function stopChrome(chrome,closed){await cleanupChromeTest({children:[chrome]});}
async function capture(file,png,profile,children){
 const launched=await launchChrome({executable:process.env.CHROME_BIN || '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',args:['--headless=new','--no-sandbox','--disable-background-networking','--no-first-run','--remote-debugging-port=0',`--user-data-dir=${profile}`,'about:blank'],directory:path.join(path.dirname(png),'chrome-startup')});
 const chrome=launched.child;children.push(chrome);let ws;
 try{const url=launched.endpoint;ws=new WebSocket(url);await new Promise((resolve,reject)=>{ws.addEventListener('open',resolve,{once:true});ws.addEventListener('error',reject,{once:true})});let sequence=0;const pending=new Map();ws.addEventListener('message',e=>{const m=JSON.parse(e.data);if(pending.has(m.id)){const [ok,no]=pending.get(m.id);pending.delete(m.id);m.error?no(Error(JSON.stringify(m.error))):ok(m.result)}});const send=(method,params={},sessionId)=>new Promise((resolve,reject)=>{const id=++sequence,timer=setTimeout(()=>reject(Error('comparison CDP timeout '+method)),15000);pending.set(id,[r=>{clearTimeout(timer);resolve(r)},e=>{clearTimeout(timer);reject(e)}]);ws.send(JSON.stringify({id,method,params,sessionId}))});const {targetId}=await send('Target.createTarget',{url:'file://'+file}),{sessionId}=await send('Target.attachToTarget',{targetId,flatten:true});await send('Emulation.setDeviceMetricsOverride',{width:2880,height:960,deviceScaleFactor:1,mobile:false},sessionId);let ready=false;for(let i=0;i<100;i++){const r=await send('Runtime.evaluate',{expression:"document.readyState==='complete' && document.images.length===2 && [...document.images].every(n=>n.complete && n.naturalWidth)",returnByValue:true},sessionId);if(r.result.value){ready=true;break};await new Promise(r=>setTimeout(r,50))};assert(ready,'comparison images failed to load');const image=await send('Page.captureScreenshot',{format:'png',captureBeyondViewport:false},sessionId);fs.writeFileSync(png,Buffer.from(image.data,'base64'));await send('Browser.close');
 }finally{await cleanupChromeTest({children:[chrome],sockets:[ws]});}
}
async function main(){
const root=path.resolve(__dirname,'..'),out=process.env.R269_GEOMETRY_OUT || path.join(os.tmpdir(),'r269-geometry'),temp=fs.mkdtempSync(path.join(os.tmpdir(),'r269-geometry-'));
const children=[];fs.mkdirSync(out,{recursive:true});const baseline=path.join(out,'baseline'),current=process.env.R269_GEOMETRY_CURRENT || path.join(out,'current');
try{
 const css=execFileSync('git',['show',geometryReference + ":backend/web/gameplay.css"],{cwd:root,encoding:'utf8'});fs.writeFileSync(path.join(temp,'gameplay.css'),css);
 const run=(folder,extra={})=>execFileSync(process.execPath,[path.join(root,'scripts/r266-browser.cjs')],{cwd:root,env:{...process.env,R266_BACKEND:process.env.R269_BACKEND || process.env.R266_BACKEND,R266_MATRIX:'1',R266_BROWSER_OUT:folder,...extra},stdio:'inherit',timeout:180000});
 run(baseline,{R287_MUTATION_PATH:'0',R266_WEB_OVERRIDE:temp,R266_MATRIX_BASELINE:'1'});if(!fs.existsSync(path.join(current,'result.json')))run(current);
 const a=JSON.parse(fs.readFileSync(path.join(baseline,'result.json'))).results,b=JSON.parse(fs.readFileSync(path.join(current,'result.json'))).results,key=r=>JSON.stringify([r.theme,r.w,r.zoom]),old=new Map(a.map(r=>[key(r),r]));assert.equal(a.length,60);assert.equal(b.length,60);let repaired=0,maxDifference=0;const differences=[];
 for(const row of b){const before=old.get(key(row));assert(before);assert.equal(row.overlaps.length,0,JSON.stringify(row));if(before.overlaps.length){repaired++;continue;}
  for(let i=0;i<row.rects.length;i++)for(let j=0;j<row.rects[i].blocks.length;j++){const x=before.rects[i].blocks[j],y=row.rects[i].blocks[j];assert.equal(x.visible,y.visible);if(!x.visible)continue;// P11 makes the KDA wrapper fill its grid track; its visible text stays protected.
  const protectedX=x.selector==='.match-kda'?x.content:x,protectedY=y.selector==='.match-kda'?y.content:y;assert(protectedX && protectedY);for(const field of ['left','top','width','height']){const difference=Math.abs(protectedX[field]-protectedY[field]);maxDifference=Math.max(maxDifference,difference);if(difference>1)differences.push({case:key(row),selector:x.selector,field,difference});}}
 }
 const report={cases:60,originalOverlapCases:repaired,maximumNormalDifference:maxDifference,differences,baseline:geometryReference+' R322 CSS with the same candidate DOM, fixture and Chromium environment'};fs.writeFileSync(path.join(out,'comparison.json'),JSON.stringify(report,null,2));assert.deepEqual(differences,[]);
 const png=folder=>fs.readFileSync(path.join(folder,'dark-p5-1440-auto.png')).toString('base64'),html=`<!doctype html><meta charset="utf-8"><title>R322 reference / candidate</title><style>body{margin:0;background:#111;color:#eee;font:24px sans-serif}header{display:flex}header span{width:1440px;padding:12px;box-sizing:border-box}main{display:flex}img{width:1440px;height:900px}</style><header><span>R322 参考 — 1440 × 自动</span><span>候选版 — 1440 × 自动</span></header><main><img src="data:image/png;base64,${png(baseline)}"><img src="data:image/png;base64,${png(current)}"></main>`;
 const file=path.join(out,'1440-auto-comparison.html');fs.writeFileSync(file,html);
 await capture(file,path.join(out,'1440-auto-comparison.png'),path.join(temp,'chrome'),children);
 console.log(JSON.stringify(report));
}finally{await cleanupChromeTest({children,directories:[temp]});}

}
module.exports={chromeClosed,stopChrome};
if(require.main===module)main().catch(e=>{console.error(e);process.exitCode=1});

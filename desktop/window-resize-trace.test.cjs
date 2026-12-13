'use strict';
const test=require('node:test'),assert=require('node:assert/strict'),{EventEmitter}=require('node:events'),{attachWindowResizeTrace}=require('./window-resize-trace.cjs');
test('R307 native resize trace caps each drag at sixty samples and always ends with summary',()=>{
 const w=new EventEmitter(),sent=[];Object.assign(w,{isDestroyed:()=>false,getBounds:()=>({x:0,y:0,width:1200,height:900}),getContentBounds:()=>({x:0,y:0,width:1200,height:860}),getMinimumSize:()=>[780,600],getBackgroundColor:()=>"#0e0c0d",webContents:{send:(channel,value)=>sent.push({channel,...value})}});let at=1000,finish;
 attachWindowResizeTrace(w,{scale:()=>1.1,theme:()=>"crimson",now:()=>at,setTimer:fn=>(finish=fn,1),clearTimer(){}});
 for(let i=0;i<300;i++){w.emit('will-resize',{},w.getBounds());w.emit('resize');at+=40;}w.emit('resized');assert.equal(sent.length,61);assert.equal(sent.at(-1).reason,'summary');assert.equal(sent.at(-1).sample,60);assert.equal(sent.at(-1).nativeBackground,'#0e0c0d');assert.equal(sent.at(-1).theme,'crimson');assert.equal(sent[0].zoom,1.1);assert.deepEqual(sent[0].minimum,[780,600]);
 w.emit('resize');finish();assert.equal(sent.at(-1).sample,1);w.emit('closed');assert.equal(w.listenerCount('resize'),0);
});
test('R328 T44 native resize trace ignores <=2px DPI jitter during window move and keeps real resizes',()=>{
 const w=new EventEmitter(),sent=[];
 let bounds={x:218,y:145,width:2259,height:1200},content={x:219,y:145,width:2258,height:1199},at=1000,finish;
 Object.assign(w,{isDestroyed:()=>false,getBounds:()=>bounds,getContentBounds:()=>content,getMinimumSize:()=>[780,600],getBackgroundColor:()=>"#0b0e14",webContents:{send:(channel,value)=>sent.push({channel,...value})}});
 attachWindowResizeTrace(w,{scale:()=>1,theme:()=>"dark",now:()=>at,setTimer:fn=>(finish=fn,1),clearTimer(){}});
 // 复现真机 L1927-L1964：平移窗口时 x/y 变化且 bounds 仅 1px 抖动，contentBounds 恒定。
 for(let i=1;i<=26;i++){
  bounds={x:218-i,y:145+(i%5),width:i%2?2260:2259,height:i%3?1199:1200};
  content={x:218-i,y:145+(i%5),width:2258,height:1199};
  w.emit('move');w.emit('resize');at+=40;
 }
 w.emit('resized');
 assert.equal(sent.length,0,'1px move jitter should not emit resize trace');
 // 真实缩放（宽度变化 >2px）必须正常发出 resize 与 summary。
 bounds={x:192,y:149,width:2301,height:1200};content={x:192,y:149,width:2300,height:1199};
 w.emit('resize');at+=40;finish();
 assert.deepEqual(sent.map(item=>item.reason),['resize','summary']);
 w.emit('closed');assert.equal(w.listenerCount('move'),0);
});
test('R328 T44 rework: onMove syncs lastX/lastY and display DPI changes pass through',()=>{
 const w=new EventEmitter(),sent=[];
 let bounds={x:100,y:100,width:1200,height:800},content={x:100,y:100,width:1200,height:760},dpi=1,at=1000,finish;
 Object.assign(w,{isDestroyed:()=>false,getBounds:()=>bounds,getContentBounds:()=>content,getMinimumSize:()=>[780,600],getBackgroundColor:()=>"#0b0e14",webContents:{send:(channel,value)=>sent.push({channel,...value})}});
 attachWindowResizeTrace(w,{scale:()=>1,displayScale:()=>dpi,theme:()=>"dark",now:()=>at,setTimer:fn=>(finish=fn,1),clearTimer(){}});
 // 1. 纯平移（无 resize）后超过 500ms，在原位触发 <=2px 的 resize 不得被误判为位移抖动。
 bounds={x:320,y:240,width:1200,height:800};content={x:320,y:240,width:1200,height:760};
 w.emit('move');
 at+=1000;
 bounds={x:320,y:240,width:1202,height:800};content={x:320,y:240,width:1202,height:760};
 w.emit('resize');finish();
 assert.deepEqual(sent.map(item=>item.reason),['resize','summary'],'small resize after settled pure move must not be dropped');
 // 2. 跨屏拖动发生 DPI 变化（1 -> 1.5）时，即使伴随 move 且宽高仅变化 <=2px，也必须放行采样。
 sent.length=0;at+=40;
 dpi=1.5;
 bounds={x:1600,y:240,width:1201,height:800};content={x:1600,y:240,width:1201,height:760};
 w.emit('move');w.emit('resize');at+=40;finish();
 assert.deepEqual(sent.map(item=>item.reason),['resize','summary'],'cross-DPI move resize must not be swallowed as jitter');
 // 3. 进入新 DPI 后继续同屏纯平移产生 <=2px 抖动，应恢复静默过滤。
 sent.length=0;
 for(let i=1;i<=5;i++){
  bounds={x:1600+i*5,y:240,width:i%2?1202:1201,height:800};
  content={x:1600+i*5,y:240,width:1201,height:760};
  w.emit('move');w.emit('resize');at+=40;
 }
 assert.equal(sent.length,0,'same-DPI move jitter after cross-DPI settle should still be filtered');
 w.emit('closed');
});

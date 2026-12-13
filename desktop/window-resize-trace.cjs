'use strict';
// Observe only: never alter bounds, minimum size or window decoration.
function defaultDisplayScale(bounds){
 if(!process.versions?.electron)return 0;
 try{
  const {screen}=require('electron');
  const factor=Number(screen?.getDisplayMatching?.(bounds)?.scaleFactor);
  return Number.isFinite(factor)&&factor>0?factor:0;
 }catch(_){return 0;}
}
function attachWindowResizeTrace(window,{scale,displayScale=defaultDisplayScale,theme=()=>"",now=Date.now,setTimer=setTimeout,clearTimer=clearTimeout}={}){
 let drag=0,count=0,last=-Infinity,timer=null,dragSized=false,lastMoveAt=-Infinity;
 const initBounds=window.getBounds(),initContent=window.getContentBounds();
 const readDpi=b=>{const v=Number(displayScale?.(b));return Number.isFinite(v)&&v>0?v:0;};
 const readScale=()=>{const v=Number(scale?.());return Number.isFinite(v)&&v>0?v:0;};
 let steadyW=initBounds.width,steadyH=initBounds.height,steadyCW=initContent.width,steadyCH=initContent.height,lastX=initBounds.x,lastY=initBounds.y,lastDpi=readDpi(initBounds),lastScale=readScale();
 const sizeChanged=(b,cb)=>Math.abs(b.width-steadyW)>2||Math.abs(b.height-steadyH)>2||Math.abs(cb.width-steadyCW)>2||Math.abs(cb.height-steadyCH)>2;
 const recordSteady=(b,cb)=>{steadyW=b.width;steadyH=b.height;steadyCW=cb.width;steadyCH=cb.height;lastX=b.x;lastY=b.y;};
 const emit=(reason,next,b=window.getBounds(),cb=window.getContentBounds())=>{if(window.isDestroyed())return;window.webContents.send('desktop-window-resize-trace',{reason,drag,sample:count,bounds:b,contentBounds:cb,minimum:window.getMinimumSize(),zoom:scale(),nativeBackground:window.getBackgroundColor?.()||"",theme:theme(),...(next?{nextBounds:next}:{})});};
 const finish=()=>{clearTimer(timer);timer=null;if(!drag)return;const b=window.getBounds(),cb=window.getContentBounds();emit('summary',null,b,cb);recordSteady(b,cb);lastDpi=readDpi(b);lastScale=readScale();drag=0;dragSized=false;};
 const sample=(reason,next)=>{
  const b=window.getBounds(),cb=window.getContentBounds(),at=now();
  const dpi=readDpi(b),uiScale=readScale(),dpiChanged=dpi!==lastDpi||uiScale!==lastScale;
  // Windows 非整数 DPI 下平移窗口会触发 ±1~2px 外框抖动的 resize；仅当位置变化或刚发生 move、未真正缩放且屏幕 DPI 未变化时忽略。
  if(reason==='resize'&&!dragSized&&!dpiChanged&&!sizeChanged(b,cb)&&(b.x!==lastX||b.y!==lastY||at-lastMoveAt<=500)){lastX=b.x;lastY=b.y;return;}
  if(dpiChanged){lastDpi=dpi;lastScale=uiScale;recordSteady(b,cb);}
  if(reason==='will-resize'||sizeChanged(b,cb)){dragSized=true;recordSteady(b,cb);}
  if(!drag){drag=at||1;count=0;last=-Infinity;}clearTimer(timer);timer=setTimer(finish,250);if(count>=60||at-last<32)return;last=at;count++;emit(reason,next,b,cb);
 };
 // 平移时同步最新窗口坐标，避免历史纯平移导致后续无关的小幅 resize 被误判为位移抖动；此处不覆盖 lastDpi 以保留跨屏 DPI 变化检测。
 const will=(_event,bounds)=>sample('will-resize',bounds),resize=()=>sample('resize'),onMove=()=>{if(window.isDestroyed())return;const b=window.getBounds();lastMoveAt=now();lastX=b.x;lastY=b.y;};
 window.on('will-resize',will);window.on('resize',resize);window.on('resized',finish);window.on('move',onMove);
 window.once('closed',()=>{clearTimer(timer);window.removeListener('will-resize',will);window.removeListener('resize',resize);window.removeListener('resized',finish);window.removeListener('move',onMove);});
}
module.exports={attachWindowResizeTrace};

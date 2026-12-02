'use strict';
const assert = require('node:assert/strict');
const {browser} = require('./r297-browser-harness.cjs');

async function verify(out) {
  const modes = ['solo','hextech-aram','arena'];
  const inject = `overview.matches = ${JSON.stringify(modes)}.map(mode => overview.matches.find(row => row.modeGroup === mode));
    overview.pagination = {begIndex:0, count:3, hasMore:false};`;
  const page = await browser({out, inject});
  try {
    await page.call('Page.navigate', {url:page.origin + '/?demo&section=overview'});
    await page.until("document.querySelectorAll('.match-entry:not(.match-pending) .match-summary').length === 3");
    for (const width of [1280, 900, 720]) {
      await page.call('Emulation.setDeviceMetricsOverride', {width, height:1000, deviceScaleFactor:1, mobile:false});
      for (const [index, mode] of modes.entries()) {
        const check = await page.evaluate(`(async () => {
          const cards = () => document.querySelectorAll('.match-entry:not(.match-pending) .match-summary');
          cards()[${index}].scrollIntoView({block:'center'});
          await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
          const card = cards()[${index}];
          const rect = card.getBoundingClientRect();
          const blocks = ['.match-result-meta','.match-champion > .game-icon','.match-loadout-mini','.match-kda',
            '.match-stats','.match-items','.match-players','.match-actions'].map(selector =>
            ({selector, box:card.querySelector(selector)?.getBoundingClientRect()})).filter(({box}) => box?.width && box.height);
          const problems = [];
          for (const [i, {selector,box}] of blocks.entries()) {
            if (box.left < rect.left-1 || box.right > rect.right+1 || box.top < rect.top-1 || box.bottom > rect.bottom+1) problems.push(selector+' clipped');
            for (const other of blocks.slice(i+1)) {
              const b = other.box;
              if (Math.min(box.right,b.right)-Math.max(box.left,b.left)>1 && Math.min(box.bottom,b.bottom)-Math.max(box.top,b.top)>1) problems.push(selector+' overlaps '+other.selector);
            }
          }
          const crest=card.querySelector('.match-tier-crest');
          if (crest) {
            const box=crest.getBoundingClientRect(), parent=crest.parentElement;
            if (box.width <= crest.offsetWidth || getComputedStyle(parent).overflow !== 'visible') problems.push('scaled rank crest clipped');
          }
          return {mode:document.querySelector('#overview-content')._overviewViewTab.data.matches[${index}].modeGroup,
            blocks:blocks.map(b=>b.selector), problems};
        })()`);
        assert.equal(check.mode, mode);
        for (const name of ['.match-champion > .game-icon','.match-kda','.match-stats','.match-actions']) assert(check.blocks.includes(name), name);
        assert.deepEqual(check.problems, [], width+' '+mode+' '+check.problems);
      }
      console.log(width, modes.join(' / '), 'passed');
    }
    const anchor = await page.evaluate(`(async () => {
      const more = document.querySelector('.match-tags-more:not([hidden])');
      more.scrollIntoView({block:'center'});
      await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
      const r=more.getBoundingClientRect();
      return {x:r.x+r.width/2,y:r.y+r.height/2};
    })()`);
    await page.call('Input.dispatchMouseEvent',{type:'mouseMoved',...anchor});
    await page.until("document.querySelector('body > #match-tags-popover:not([hidden])')");
    assert.equal(await page.evaluate(`(() => {
      const panel = document.querySelector('#match-tags-popover'), r=panel.getBoundingClientRect();
      return panel.childElementCount>0 && r.left>=0 && r.right<=innerWidth && r.top>=0 && r.bottom<=innerHeight &&
        panel.contains(document.elementFromPoint(r.x+r.width/2,r.y+r.height/2));
    })()`),true);
    // Exercise actual pointer and keyboard input on the same production control.
    const point = await page.evaluate(`(async () => {
      const el=document.querySelector('.match-actions .match-expand'); el.scrollIntoView({block:'center'});
      await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
      const r=el.getBoundingClientRect(); return {x:r.x+r.width/2,y:r.y+r.height/2};
    })()`);
    await page.call('Input.dispatchMouseEvent',{type:'mouseMoved',x:1,y:1});
    await page.call('Input.dispatchMouseEvent',{type:'mouseMoved',...point});
    await page.until("document.querySelector('body > #global-tooltip[data-shown]:not([hidden])')");
    assert.equal(await page.evaluate(`(() => {
      const r=document.querySelector('#global-tooltip').getBoundingClientRect();
      return r.width>0 && r.left>=0 && r.right<=innerWidth && r.top>=0 && r.bottom<=innerHeight;
    })()`),true);
    for (const type of ['mousePressed','mouseReleased']) await page.call('Input.dispatchMouseEvent',{type,button:'left',clickCount:1,...point});
    assert.equal(await page.evaluate("document.activeElement.matches('.match-expand') && getComputedStyle(document.activeElement).outlineStyle === 'none'"),true);
    for (const type of ['keyDown','keyUp']) await page.call('Input.dispatchKeyEvent',{type,key:'Tab',code:'Tab',windowsVirtualKeyCode:9});
    assert.equal(await page.evaluate("document.activeElement.matches(':focus-visible') && getComputedStyle(document.activeElement).outlineStyle !== 'none'"),true);
    await page.evaluate(`(async () => {
      const button=document.querySelector('[data-match-more-select] [data-app-select-trigger]');
      button.scrollIntoView({block:'center'});
      await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
      button.click();
    })()`);
    await page.until("document.querySelector('[role=menu][aria-label=更多游戏类型]:not([hidden])')");
    assert.equal(await page.evaluate(`(() => {
      const menu=document.querySelector('[role=menu][aria-label=更多游戏类型]'), r=menu.getBoundingClientRect();
      return r.width>0 && r.left>=0 && r.right<=innerWidth && r.top>=0 && r.bottom<=innerHeight &&
        menu.contains(document.elementFromPoint(r.x+r.width/2,r.y+r.height/2));
    })()`),true);
    assert.deepEqual(page.errors,[]);
  } finally { await page.stop(); }
}
if (require.main === module) verify(process.argv[2]).catch(error=>{console.error(error);process.exitCode=1;});

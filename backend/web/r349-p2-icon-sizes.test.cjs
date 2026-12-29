"use strict";

// R349 P2：顶栏游戏中心手柄图标三档加大与未登录页三种入口卡片图标/箭头加大回归测试
const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");

const css_text = fs.readFileSync(path.join(__dirname, "app.css"), "utf8");
const app_js_text = fs.readFileSync(path.join(__dirname, "app.js"), "utf8");

test("R349 P2-1 顶栏仅加大 #game-center-button 内手柄图标（22px / 19px / 15px），按钮外框与其他图标不变", () => {
  assert.match(css_text, /:root\{--topbar-control-size:40px;--topbar-icon-size:18px\}/);
  assert.match(css_text, /\.topbar #game-center-button>\.control-icon\s*\{\s*width:22px;\s*height:22px;\s*\}/);
  assert.match(
    css_text,
    /@container topbar \(max-width:455px\)\s*\{[\s\S]*?\.topbar\[data-topbar-compact="3"\] #game-center-button>\.control-icon\s*\{\s*width:19px;\s*height:19px;\s*\}/,
  );
  assert.match(
    css_text,
    /@container topbar \(max-width:310px\)\s*\{[\s\S]*?\.topbar\[data-topbar-compact="3"\] #game-center-button>\.control-icon\s*\{\s*width:15px;\s*height:15px;\s*\}/,
  );
  // 按钮外框几何与圆角保持不变
  assert.match(css_text, /\.topbar :is\(#game-center-button,#announcements-button,#update-open\)\{width:var\(--topbar-control-size\);[^}]*border-radius:10px\}/);
});

test("R349 P2-2/P2-3 未登录页三种入口卡片统一 .launcher-kind 56px/19px、网格列宽 56px、.launcher-arrow 32px 垂直居中", () => {
  assert.match(css_text, /\.launcher-card\s*\{[^}]*grid-template-columns:\s*56px minmax\(0,1fr\) auto;[^}]*align-items:\s*center;/);
  assert.match(css_text, /\.launcher-kind\s*\{[^}]*width:\s*56px;\s*height:\s*56px;[^}]*font-size:\s*19px;\s*font-weight:\s*800;/);
  assert.match(css_text, /\.launcher-arrow\s*\{[^}]*align-items:\s*center;[^}]*align-self:\s*center;[^}]*line-height:\s*1;[^}]*color:\s*var\(--primary-strong\);\s*font-size:\s*32px;/);
  // 国服纯净入口 (L)、WeGame (W)、外服 Riot 客户端 (R) 三种卡片共用同一渲染结构
  assert.match(app_js_text, /class="launcher-card"[\s\S]*?<span class="launcher-kind">\$\{escapeHTML\(isTCLS \? "L" : item\.id === "wegame" \? "W" : "R"\)\}<\/span>[\s\S]*?<span class="launcher-arrow"/);
});

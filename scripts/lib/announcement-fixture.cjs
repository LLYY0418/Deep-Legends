'use strict';
// 浏览器护栏需要至少一条公告；线上公告可以为空，所以这里用固定样例。
module.exports = (revision, popup = true) => [{
  id: 'sample-notice', revision, popup, title: '样例公告', summary: '样例摘要。',
  content: '## 样例公告\n\n从每晚**21**点左右开始维护。\n\n### 影响范围\n- 对局记录；\n- 对局详情。\n\n### 建议\n- 稍后再查看。',
  images: [], publishedAt: '2026-10-14T00:00:00+08:00', updatedAt: '2026-10-19T00:00:00+08:00',
}];

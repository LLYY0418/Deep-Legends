'use strict';
const cp=require('node:child_process'),fs=require('node:fs'),path=require('node:path');
const ignored = new Set(['true', 'false', 'null', 'undefined']);
function literals(source) {
 const values = new Set();
 const keep = value => {
  if (!ignored.has(value) && (value.length >= 3 || /^\.\d+$/.test(value))) values.add(value);
 };
 for (const line of source.split('\n')) {
  const code = line.replace(/(["'`])((?:\\.|(?!\1).)*?)\1/g, (_, quote, value) => {
   keep(value);
   return ' ';
  });
  for (const match of code.matchAll(/(?<![\w.])(?:\d+(?:\.\d+){0,2}|\.\d+)\b/g)) keep(match[0]);
 }
 return values;
}
function product(file){if(file.startsWith('desktop/')&&!['desktop/package.json','desktop/package-lock.json',...require('../../desktop/package.json').build.files.map(f=>'desktop/'+f)].includes(file))return false;return /^(?:backend\/|desktop\/|installer\/|relay\/riot-worker\/)/.test(file)&&!/(?:_test\.go|\.test\.[cm]?js|-harness\.cjs|-layout\.cjs|-browser\.cjs)$|\/(?:testdata|test-fixtures|node_modules)\//.test(file);}
function testInput(file){return /^(?:scripts\/|backend\/|desktop\/|installer\/|relay\/)/.test(file)&&(/(?:_test\.go|\.test\.[cm]?js|\.(?:py|ps1))$|\/(?:testdata|test-fixtures)\/|^scripts\//.test(file));}
// Relocated literals can become an object key or appear inside a longer statement.
function containsValue(text, value) {
 const numeric = /^(?:\d+(?:\.\d+)*|\.\d+)$/.test(value);
 for (let at = text.indexOf(value); at >= 0; at = text.indexOf(value, at + value.length)) {
  if (!numeric || (!/[\d.]/.test(text[at-1] || ' ') && !/[\d.]/.test(text[at+value.length] || ' '))) return true;
 }
 return false;
}
function scanValues(changes,files){
 const added = changes.map(change => change.added).join("\n"), old = new Map();
 for (const change of changes) {
  if (product(change.file)) for (const value of literals(change.removed)) {
   if (!old.has(value)) old.set(value, change.file);
  }
 }
 for (const value of old.keys()) if (containsValue(added, value)) old.delete(value);
 const hits = [];
 for (const [file, source] of Object.entries(files)) {
  if (!testInput(file)) continue;
  for (const [index, line] of source.split('\n').entries()) for (const [value, from] of old) {
   if (containsValue(line, value)) hits.push({file, line:index+1, value, from, source:line.trim()});
  }
 }
 return hits;
}
function scanRepository(root,base){
 const git=args=>cp.execFileSync('git',args,{cwd:root,encoding:'utf8',maxBuffer:64*1024*1024});
 const changes=[],diff=git(['diff','--no-ext-diff','--no-renames','--unified=0',base,'--']);let current, previous;
 for (const line of diff.split('\n')) {
  if (line.startsWith('diff --git ')) {
   current = previous = undefined;
  } else if (!current && line.startsWith('--- a/')) {
   previous = line.slice(6);
  } else if (!current && (line.startsWith('+++ b/') || line === '+++ /dev/null')) {
   current = {file:line === '+++ /dev/null' ? previous : line.slice(6), removed:'', added:''};
   changes.push(current);
  } else if (current && line[0] === '-') {
   current.removed += line.slice(1)+'\n';
  } else if (current && line[0] === '+') {
   current.added += line.slice(1)+'\n';
  }
 }
 const files={};for(const file of git(['ls-files','-co','--exclude-standard','-z']).split('\0').filter(Boolean))if(testInput(file)&&fs.existsSync(path.join(root,file))&&/\.(?:go|cjs|mjs|js|json|py|ps1|html|txt)$/.test(file))files[file]=fs.readFileSync(path.join(root,file),'utf8');
 return scanValues(changes,files);
}
module.exports={literals,product,testInput,scanValues,scanRepository};

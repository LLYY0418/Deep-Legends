"use strict";
const test=require("node:test"),assert=require("node:assert/strict"),fs=require("node:fs"),os=require("node:os"),path=require("node:path");
const {backendHash,prewarmBackendHash,verifyBackend}=require("./backend-integrity.cjs");
const {generateBackendDigest}=require("./generate-backend-digest.cjs");
test("R232 generated digest detects replaced backend without adjacent checksum trust",t=>{
  const root=fs.mkdtempSync(path.join(os.tmpdir(),"r232-digest-"));t.after(()=>fs.rmSync(root,{recursive:true,force:true}));
  fs.mkdirSync(path.join(root,"backend"));const file=path.join(root,"backend/loot-service.exe");fs.writeFileSync(file,Buffer.alloc(3*1024*1024,42));
  const digest=generateBackendDigest(root);assert.equal(digest,backendHash(file));assert.equal(require(path.join(root,"backend-digest.cjs")),digest);assert.equal(verifyBackend(file,digest),true);
  fs.writeFileSync(file,"replaced");fs.writeFileSync(file+".sha256",backendHash(file));assert.throws(()=>verifyBackend(file,digest),/校验失败/);assert.throws(()=>verifyBackend(file,""),/校验失败/);
});

test("R341 streaming backendHash matches prewarmBackendHash and rejects same-size and size-changed tampering", async t => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "r341-integrity-"));
  t.after(() => fs.rmSync(root, { recursive: true, force: true }));
  const file = path.join(root, "loot-service.exe");
  const original = Buffer.alloc(1024 * 1024 + 137, 0x5a);
  original.write("DEEP-LEGENDS-R341", 512 * 1024);
  fs.writeFileSync(file, original);
  // 模拟真实已安装文件（时间戳早于当前），避免高速连续写入撞上部分文件系统时间戳量化桶。
  const past = new Date(Date.now() - 10_000);
  fs.utimesSync(file, past, past);

  const expected = backendHash(file);
  const warmed = await prewarmBackendHash(file);
  assert.ok(warmed, "prewarmBackendHash 应返回预热指纹");
  assert.equal(warmed.digest, expected);
  assert.equal(warmed.size, BigInt(original.length));

  // 命中预热缓存后 verifyBackend 应直接 O(1) 复用，不再触发同步 openSync 重算。
  const realOpenSync = fs.openSync;
  let openCalls = 0;
  fs.openSync = (...args) => { openCalls++; return realOpenSync.apply(fs, args); };
  try {
    assert.equal(verifyBackend(file, expected), true);
    assert.equal(openCalls, 0, "指纹未变化时 verifyBackend 必须复用预热摘要而非重新打开文件");
  } finally {
    fs.openSync = realOpenSync;
  }

  // 同大小篡改（总字节数完全不变，仅改 1 字节）必须命中时间戳变化并重算拦截。
  const sameSizeTampered = Buffer.from(original);
  sameSizeTampered[600 * 1024] ^= 0xff;
  assert.equal(sameSizeTampered.length, original.length);
  fs.writeFileSync(file, sameSizeTampered);
  assert.throws(() => verifyBackend(file, expected), /校验失败/);

  // 变大小篡改同样必须拦截。
  const resizedTampered = Buffer.concat([original, Buffer.from("!")]);
  fs.writeFileSync(file, resizedTampered);
  assert.throws(() => verifyBackend(file, expected), /校验失败/);

  // 即使重新预热篡改后的文件，verifyBackend 仍应以原始 expected 摘要拦截。
  const rewarmed = await prewarmBackendHash(file);
  assert.ok(rewarmed && rewarmed.digest !== expected);
  assert.throws(() => verifyBackend(file, expected), /校验失败/);
});

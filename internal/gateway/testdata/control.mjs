import { generateKeyPairSync, createHash, sign } from 'node:crypto';
import { createRequire } from 'node:module';
import { readFileSync } from 'node:fs';
import assert from 'node:assert/strict';
import { pathToFileURL } from 'node:url';
import { join } from 'node:path';

const require = createRequire(join(process.env.LLMGW_CONTROL_FIXTURE, 'package.json'));
const load = name => import(pathToFileURL(require.resolve('@openclaw/' + name)));
const { GatewayClient } = await load('gateway-client');
const { PROTOCOL_VERSION, HelloOkSchema, EventFrameSchema } = await load('gateway-protocol');
const { Check } = await import(pathToFileURL(require.resolve('typebox/value')));
for (const name of ['gateway-client','gateway-protocol']) {
  const manifest = JSON.parse(readFileSync(join(process.env.LLMGW_CONTROL_FIXTURE,'node_modules','@openclaw',name,'package.json')));
  assert.equal(manifest.version,'2026.12.25');
}
assert.equal(PROTOCOL_VERSION, 4);
const {publicKey, privateKey} = generateKeyPairSync('ed25519');
const raw = publicKey.export({format:'der', type:'spki'}).subarray(-32);
const deviceIdentity = {
  deviceId: createHash('sha256').update(raw).digest('hex'),
  privateKeyPem: privateKey.export({format:'pem', type:'pkcs8'}),
  publicKeyPem: publicKey.export({format:'pem', type:'spki'}),
};
const token = readFileSync(0,'utf8');
await new Promise((resolve, reject) => {
  const timer = setTimeout(() => finish(new Error('pinned client timeout')), 8500);
  function finish(err) {
    clearTimeout(timer);
    if (err) console.error(err.message);
    setImmediate(() => client.stop());
    if (err) reject(err); else resolve();
  }
  const client = new GatewayClient({
    url: process.argv[2], token, deviceIdentity, role:'operator', scopes:['operator.read'],
    clientName:'cli', mode:'cli', platform:'win32', clientVersion:'2026.12.25',
    minProtocol:4, maxProtocol:4, caps:[],
    hostDeps:{
      signDevicePayload: (_,text) => {
        return sign(null,Buffer.from(text),privateKey).toString('base64url');
      },
      publicKeyRawBase64UrlFromPem: () => raw.toString('base64url'),
    },
    onConnectError: finish,
    onEvent: event => {
      if (event.event === 'tick') {
        assert.ok(Check(EventFrameSchema,event));
        assert.ok(Number.isInteger(event.payload.ts));
        finish();
      }
    },
    onHelloOk: async hello => {
      try {
        assert.equal(hello.protocol, 4);
        assert.ok(Check(HelloOkSchema,hello));
        assert.deepEqual(hello.features.methods,['health','system-presence']);
        assert.equal((await client.request('health',{})).ok,true);
        assert.deepEqual(await client.request('system-presence',{}),[]);
        await assert.rejects(client.request('config.get',{}));
      } catch (error) { finish(error); }
    },
  });
  client.start();
});

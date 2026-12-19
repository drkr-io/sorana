// Records Go<->JS frame-crypto vectors with livekit-client's own E2EE worker
// (the code Element Call runs), driven outside a browser. Run through
// TestRecordJSVectors; see vectors_test.go.
//
// usage: LIVEKIT_CLIENT=<dir of the livekit-client package> node jsvectors.mjs in.json out.json
//
// in.json:  { jsSecrets: [b64, b64], soranaSecrets: [b64 per key index], rotateAt: n,
//             encode: [b64 Opus packets], decode: [b64 Go-encrypted frames] }
// out.json: { encoded: [b64], decoded: [b64 | null] }
//
// The JS publisher "js" sends with key index 0 and switches to index 1 after
// rotateAt frames. The Go publisher's frames are decrypted as identity
// "sorana", holding every index of soranaSecrets.
import fs from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';

const [inPath, outPath] = process.argv.slice(2);
const input = JSON.parse(fs.readFileSync(inPath, 'utf8'));
const b64 = (u8) => Buffer.from(u8).toString('base64');
const unb64 = (s) => new Uint8Array(Buffer.from(s, 'base64'));
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// The worker is a module meant for a Worker global scope.
globalThis.self = globalThis;
globalThis.onmessage = null;
globalThis.postMessage = () => {};
globalThis.RTCEncodedAudioFrame = class {};
await import(pathToFileURL(path.join(process.env.LIVEKIT_CLIENT, 'dist/livekit-client.e2ee.worker.mjs')).href);
const send = async (kind, data) => {
  globalThis.onmessage({ data: { kind, data } });
  await sleep(50); // the worker runs messages on an async queue
};

// Element Call's MatrixKeyProvider options.
await send('init', {
  loglevel: 'error',
  keyProviderOptions: { sharedKey: false, ratchetSalt: 'LKFrameEncryptionKey', ratchetWindowSize: 10, failureTolerance: 10, keyringSize: 256, keySize: 128 },
});
await send('enable', { enabled: true, local: true, participantIdentity: 'js' });

const material = (secret) => crypto.subtle.importKey('raw', unb64(secret), 'HKDF', false, ['deriveBits', 'deriveKey']);
for (const [i, s] of input.soranaSecrets.entries()) {
  await send('setKey', { participantIdentity: 'sorana', key: await material(s), keyIndex: i, updateCurrentKeyIndex: false });
}
await send('setKey', { participantIdentity: 'js', key: await material(input.jsSecrets[0]), keyIndex: 0, updateCurrentKeyIndex: true });

// pipe runs frames through one worker transform and collects what comes out,
// in order; a dropped frame comes out as null. onFrame runs before frame i.
async function pipe(kind, identity, packets, onFrame) {
  let ctl;
  const readable = new ReadableStream({ start: (c) => { ctl = c; } });
  const out = [];
  const writable = new WritableStream({ write: (f) => { out[f.seq] = new Uint8Array(f.data); } });
  await send(kind, { participantIdentity: identity, trackId: `${kind}-track`, readableStream: readable, writableStream: writable, encrypted: true });
  let ts = 960;
  for (const [i, p] of packets.entries()) {
    await onFrame?.(i);
    const data = unb64(p);
    ctl.enqueue({ seq: i, data: data.buffer, timestamp: ts, getMetadata: () => ({ synchronizationSource: 0x50a2a, rtpTimestamp: ts }) });
    ts += 960;
    await sleep(2);
  }
  await sleep(200);
  return packets.map((_, i) => (out[i] ? b64(out[i]) : null));
}

const encoded = await pipe('encode', 'js', input.encode, async (i) => {
  if (i === input.rotateAt) {
    await send('setKey', { participantIdentity: 'js', key: await material(input.jsSecrets[1]), keyIndex: 1, updateCurrentKeyIndex: true });
  }
});
const decoded = await pipe('decode', 'sorana', input.decode);
fs.writeFileSync(outPath, JSON.stringify({ encoded, decoded }));
process.exit(0);

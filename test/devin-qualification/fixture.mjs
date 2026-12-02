import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { closeSync, openSync } from 'node:fs';
import { mkdir, writeFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import { join, resolve } from 'node:path';
import { setTimeout as delay } from 'node:timers/promises';

const host = '127.0.0.1';
const model = 'devin/swe-2';
const rpc = '/exa.api_server_pb.ApiServerService/GetChatMessage';
const clientKey = 'qualification-client-fixture';
const upstreamToken = 'qualification-devin-fixture';
const callID = 'call_qualification';
const toolName = 'lookup_fixture';
const argumentsFixture = { label: 'cobalt' };
const toolResult = 'fixture-value:cobalt';
const firstText = 'Fixture verified ';
const finalText = firstText + 'cobalt';
const userMessage = { role: 'user', content: 'Look up the fixture label.' };
const tools = [{
  type: 'function',
  function: {
    name: toolName,
    description: 'Look up a label in the local fixture.',
    parameters: { type: 'object', properties: { label: { type: 'string' } }, required: ['label'] },
  },
}];

// Only the Connect envelope and protobuf field types used by this fixture are needed.
// Request field numbers come from BuildDevinGetChatMessageRequest in helps/devin_wire.go.
function varint(value) {
  const bytes = [];
  while (value > 127) {
    bytes.push((value % 128) | 128);
    value = Math.floor(value / 128);
  }
  return Buffer.from([...bytes, value]);
}

function bytesField(number, value) {
  const bytes = Buffer.from(value);
  return Buffer.concat([varint(number * 8 + 2), varint(bytes.length), bytes]);
}

function frame(payload, flag = 0) {
  const header = Buffer.alloc(5);
  header[0] = flag;
  header.writeUInt32BE(payload.length, 1);
  return Buffer.concat([header, payload]);
}

function fields(bytes) {
  let offset = 0;
  const result = new Map();
  function readVarint() {
    let value = 0;
    for (let factor = 1; offset < bytes.length; factor *= 128) {
      const byte = bytes[offset++];
      value += (byte & 127) * factor;
      assert(Number.isSafeInteger(value), 'unsupported protobuf varint');
      if (!(byte & 128)) return value;
    }
    throw new Error('truncated protobuf varint');
  }

  while (offset < bytes.length) {
    const tag = readVarint();
    const number = Math.floor(tag / 8);
    const type = tag % 8;
    assert(number > 0, 'invalid protobuf field number');
    let value;
    if (type === 0) {
      value = readVarint();
    } else {
      assert([1, 2, 5].includes(type), 'unexpected protobuf wire type');
      const length = type === 2 ? readVarint() : type === 1 ? 8 : 4;
      assert(offset + length <= bytes.length, 'truncated protobuf field');
      value = bytes.subarray(offset, offset + length);
      offset += length;
    }
    if (!result.has(number)) result.set(number, []);
    result.get(number).push(value);
  }
  return result;
}

const field = (message, number) => message.get(number)?.[0];
const string = (message, number) => field(message, number)?.toString();
const trailer = frame(Buffer.from('{}'), 2);
const stop = (reason) => frame(Buffer.concat([varint(5 * 8), varint(reason)]));

function toolFrame(args, first = false) {
  return frame(bytesField(6, Buffer.concat([
    bytesField(1, callID),
    ...(first ? [bytesField(2, toolName)] : []),
    bytesField(3, args),
    Buffer.from([4 * 8, 0]),
  ])));
}

async function listen(server) {
  server.listen(0, host);
  await once(server, 'listening');
  return server.address().port;
}

function close(server) {
  return new Promise((done) => {
    server.close(done);
    server.closeAllConnections();
  });
}

async function reservePort() {
  const reservation = createServer();
  const port = await listen(reservation);
  await close(reservation);
  return port;
}

function makeUpstream() {
  const requests = [];
  const errors = [];
  let releaseAnswer = () => {};
  const server = createServer(async (req, res) => {
    try {
      assert.equal(req.method, 'POST');
      assert.equal(req.url, rpc);
      assert.equal(req.headers['content-type'], 'application/connect+proto');
      assert(
        req.headers.authorization === `Basic ${upstreamToken}-${upstreamToken}`,
        'synthetic upstream authorization missing',
      );
      const chunks = [];
      for await (const chunk of req) chunks.push(chunk);
      const body = Buffer.concat(chunks);
      assert(body.length >= 5, 'missing Connect frame');
      assert.equal(body[0], 0);
      assert.equal(body.readUInt32BE(1), body.length - 5);
      const request = fields(body.subarray(5));
      const uid = string(request, 21);
      assert.equal(uid, 'swe-2-high');
      const definitions = (request.get(10) ?? []).map(fields);
      assert.deepEqual(definitions.map((definition) => string(definition, 1)), [toolName]);
      const history = (request.get(3) ?? []).map(fields);
      const sources = history.map((message) => field(message, 2));
      assert.equal(string(history[0], 3), userMessage.content);

      res.setHeader('Content-Type', 'application/connect+proto');
      if (requests.length === 0) {
        assert.deepEqual(sources, [1]);
        requests.push({ uid, sources, tools: [toolName] });
        const args = JSON.stringify(argumentsFixture);
        res.write(toolFrame(args.slice(0, 10), true));
        res.write(toolFrame(args.slice(10)));
        res.end(Buffer.concat([stop(10), trailer]));
        return;
      }

      assert.equal(requests.length, 1, 'unexpected extra Devin request');
      assert.deepEqual(sources, [1, 2, 4]);
      const calls = (history[1].get(6) ?? []).map(fields);
      assert.equal(calls.length, 1);
      const upstreamCall = {
        id: string(calls[0], 1),
        name: string(calls[0], 2),
        args: JSON.parse(string(calls[0], 3)),
      };
      assert.deepEqual(upstreamCall, { id: callID, name: toolName, args: argumentsFixture });
      const result = { id: string(history[2], 7), content: string(history[2], 3) };
      assert.deepEqual(result, { id: callID, content: toolResult });
      requests.push({ uid, sources, call: upstreamCall, result });

      // The client must receive the first text delta before the fixture finishes.
      const clientSawDelta = new Promise((done) => { releaseAnswer = done; });
      res.on('close', releaseAnswer);
      res.write(frame(bytesField(3, firstText)));
      await clientSawDelta;
      res.end(Buffer.concat([frame(bytesField(3, result.content.split(':')[1])), stop(2), trailer]));
    } catch (error) {
      errors.push(error.message);
      res.statusCode = 400;
      res.end(error.message);
    }
  });
  server.on('connect', (_request, socket) => {
    errors.push('unexpected outbound CONNECT');
    socket.end('HTTP/1.1 403 Forbidden\r\n\r\n');
  });
  return { server, requests, errors, sawDelta: () => releaseAnswer() };
}

async function ready(gateway, child) {
  const until = Date.now() + 12_000;
  while (Date.now() < until && child.exitCode === null && child.signalCode === null) {
    try {
      const health = await fetch(gateway + '/healthz', { signal: AbortSignal.timeout(600) });
      await health.body?.cancel();
      if (health.ok) return;
    } catch {
      // The fixture process may still be starting.
    }
    await delay(50);
  }
  throw new Error('qualification gateway did not start; inspect gateway.log');
}

async function chat(gateway, messages, onText = () => {}) {
  const response = await fetch(gateway + '/v1/chat/completions', {
    method: 'POST',
    headers: {
      Authorization: `Bearer ${clientKey}`,
      'Content-Type': 'application/json',
      Accept: 'text/event-stream',
    },
    body: JSON.stringify({ model, messages, tools, stream: true }),
    signal: AbortSignal.timeout(12_000),
  });
  assert.equal(response.status, 200, `chat HTTP ${response.status}: ${response.ok ? '' : await response.text()}`);
  assert.match(response.headers.get('content-type') ?? '', /^text\/event-stream\b/);

  const calls = new Map();
  const finishes = [];
  const eventKinds = [];
  const models = new Set();
  let text = '';
  let done = false;
  let pending = '';
  const decoder = new TextDecoder();

  for await (const chunk of response.body) {
    pending += decoder.decode(chunk, { stream: true });
    const lines = pending.split('\n');
    pending = lines.pop();
    for (const line of lines) {
      if (!line.startsWith('data:')) continue;
      assert(!done, 'data after SSE [DONE]');
      const payload = line.slice(5).trim();
      if (payload === '[DONE]') {
        done = true;
        continue;
      }
      const event = JSON.parse(payload);
      assert(!event.error, `SSE error: ${JSON.stringify(event.error)}`);
      assert.equal(event.object, 'chat.completion.chunk');
      models.add(event.model);
      for (const choice of event.choices) {
        const delta = choice.delta;
        if (delta.role) eventKinds.push(`role:${delta.role}`);
        if (typeof delta.content === 'string' && delta.content !== '') {
          text += delta.content;
          eventKinds.push('text');
          onText(delta.content);
        }
        for (const call of delta.tool_calls ?? []) {
          eventKinds.push('tool_call');
          if (!calls.has(call.index)) calls.set(call.index, { function: { name: '', arguments: '' } });
          const accumulated = calls.get(call.index);
          if (call.id) {
            assert(!accumulated.id || accumulated.id === call.id, 'tool ID changed mid-stream');
            accumulated.id = call.id;
          }
          if (call.type) accumulated.type = call.type;
          accumulated.function.name += call.function?.name ?? '';
          accumulated.function.arguments += call.function?.arguments ?? '';
        }
        if (choice.finish_reason) finishes.push(choice.finish_reason);
      }
    }
  }

  assert.equal(pending + decoder.decode(), '', 'unterminated SSE record');
  assert(done, 'missing SSE [DONE]');
  assert.deepEqual([...models], [model]);
  return { models: [...models], eventKinds, finishes, calls: [...calls.values()], text, done };
}

async function qualify(binary, trial) {
  const upstream = makeUpstream();
  const origin = `http://${host}:${await listen(upstream.server)}`;
  let child;
  let completed;
  try {
    const port = await reservePort();
    const gateway = `http://${host}:${port}`;
    const runtime = join(trial, 'runtime');
    const authDir = join(runtime, 'auths');
    const config = join(runtime, 'config.yaml');
    await mkdir(authDir, { recursive: true, mode: 0o700 });
    await writeFile(join(authDir, 'devin-fixture.json'), JSON.stringify({
      type: 'devin', session_token: upstreamToken, base_url: origin,
      last_refresh: new Date().toISOString(), device_seed: 'qualification-fixture',
    }), { mode: 0o600 });
    await writeFile(config, `config-version: 8
server:
  host: ${host}
  port: ${port}
  kv-store:
    disabled: true
management:
  disable-control-panel: true
access:
  api-keys: [${clientKey}]
oauth:
  auth-dir: ${JSON.stringify(authDir)}
`, { mode: 0o600 });

    const log = openSync(join(trial, 'gateway.log'), 'w', 0o600);
    try {
      child = spawn(binary, ['--config', config, '--local-model', '--no-browser'], {
        cwd: runtime,
        env: {
          PATH: '/usr/bin:/bin', HOME: runtime, TMPDIR: runtime, GOMAXPROCS: '2',
          HTTP_PROXY: origin, HTTPS_PROXY: origin, ALL_PROXY: origin, NO_PROXY: host,
        },
        stdio: ['ignore', log, log],
      });
      completed = once(child, 'exit');
      // A spawn error is consumed by the startup check and cleanup below.
      completed.catch(() => {});
      await once(child, 'spawn');
    } finally {
      closeSync(log);
    }

    await ready(gateway, child);
    const modelsResponse = await fetch(gateway + '/v1/models', {
      headers: { Authorization: `Bearer ${clientKey}` },
      signal: AbortSignal.timeout(5_000),
    });
    assert.equal(modelsResponse.status, 200);
    const catalog = await modelsResponse.json();
    assert.equal(catalog.object, 'list');
    const matches = catalog.data.filter((item) => item.id === model);
    assert.equal(matches.length, 1, 'expected exact launcher model ID');
    assert.equal(matches[0].object, 'model');

    const first = await chat(gateway, [userMessage]);
    assert.deepEqual(first.finishes, ['tool_calls']);
    assert.equal(first.calls.length, 1);
    const [call] = first.calls;
    assert.equal(call.id, callID);
    assert.equal(call.type, 'function');
    assert.equal(call.function.name, toolName);
    const args = JSON.parse(call.function.arguments);
    assert.deepEqual(args, argumentsFixture);
    assert.equal(first.text, '');

    const second = await chat(gateway, [
      userMessage,
      { role: 'assistant', content: null, tool_calls: [call] },
      { role: 'tool', tool_call_id: call.id, content: 'fixture-value:' + args.label },
    ], upstream.sawDelta);
    assert.deepEqual(second.finishes, ['stop']);
    assert.deepEqual(second.calls, []);
    assert.equal(second.text, finalText);
    assert.equal(upstream.requests.length, 2);
    assert.deepEqual(upstream.errors, []);

    console.log(JSON.stringify({
      catalog: { launcherModel: matches[0], ids: catalog.data.map(({ id }) => id).sort() },
      streams: [first, second], upstream: upstream.requests,
    }, null, 2));
  } catch (error) {
    for (const message of upstream.errors) console.error('Fixture:', message);
    throw error;
  } finally {
    if (child?.pid && child.exitCode === null && child.signalCode === null) {
      child.kill('SIGTERM');
      const force = setTimeout(() => child.kill('SIGKILL'), 2_000);
      try {
        await completed;
      } finally {
        clearTimeout(force);
      }
    }
    await close(upstream.server);
  }
}

const [binary, trial] = process.argv.slice(2);
assert(binary && trial, 'usage: node fixture.mjs TEMP_GATEWAY_BINARY TRIAL_DIRECTORY');
await qualify(resolve(binary), resolve(trial));

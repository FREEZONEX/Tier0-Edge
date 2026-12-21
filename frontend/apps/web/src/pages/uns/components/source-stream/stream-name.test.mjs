import { test } from 'node:test';
import assert from 'node:assert/strict';
import { MAX_LENGTHS } from '../../../../utils/limits.ts';
import { availableStreamName, streamNameBase } from './stream-name.ts';

test('a free name uses the protocol and the source without a sequence number', async () => {
  const base = streamNameBase('OPC UA', ' plant0 ');
  assert.equal(base, 'OPC UA · plant0');
  assert.equal(await availableStreamName(base, async () => ({ list: [], total: 0 })), base);
});

test('numbered names fit Unicode limits and include existing names on later registry pages', async () => {
  const base = streamNameBase('MQTT JSON', '🌲'.repeat(MAX_LENGTHS.name));
  assert.equal(Array.from(base).length, MAX_LENGTHS.name);
  const second = Array.from(base).slice(0, -4).join('') + ' (2)';
  let reads = 0;
  const result = await availableStreamName(base, async (search, page, size) => {
    reads++;
    assert.ok(base.startsWith(search) && second.startsWith(search));
    return {
      list: page === 1 ? Array.from({ length: size }, () => ({ name: base.toLowerCase() })) : [{ name: second }],
      total: size + 1,
    };
  });
  assert.equal(reads, 2);
  assert.equal(result, Array.from(base).slice(0, -4).join('') + ' (3)');
  assert.equal(Array.from(result).length, MAX_LENGTHS.name);
});

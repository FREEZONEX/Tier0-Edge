import assert from 'node:assert/strict';
import test from 'node:test';
import { shortModbusReading } from './modbus-reading.ts';

const ref = 'modbus:tank_temperature';

test('历史 Modbus 读数只简写与短十进制相邻的长尾', () => {
  assert.equal(shortModbusReading(3149 * 0.01, ref), '31.49');
  assert.equal(shortModbusReading(-3149 * 0.01, ref), '-31.49');
  assert.equal(shortModbusReading(0.1 + 0.2, ref), '0.3');
  assert.equal(shortModbusReading(31.49000000000001, ref), undefined);
  assert.equal(shortModbusReading(31.49, ref), undefined);
});

test('保留满精度小数、整数边界、微小量以及非数值样本', () => {
  for (const value of [
    1.2345678901234567,
    1.0000000000000002,
    10000000000000.002,
    1.2345678901234567e-22,
    Number.MIN_VALUE,
    Number.MAX_SAFE_INTEGER,
    Number.MAX_VALUE,
    NaN,
    Infinity,
    '18446744073709551615',
    false,
    null,
    undefined,
    { value: 3149 * 0.01 },
  ]) {
    assert.equal(shortModbusReading(value, ref), undefined);
  }
  assert.equal(shortModbusReading(3149 * 0.01, 'opcua:temperature'), undefined);
  assert.equal(shortModbusReading(3149 * 0.01, undefined), undefined);
});

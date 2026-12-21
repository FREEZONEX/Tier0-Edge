/** 仅简写 Modbus 样本中与短十进制相距一个浮点间距的长尾。 */
export function shortModbusReading(value: unknown, resourceRef: unknown): string | undefined {
  if (typeof resourceRef !== 'string' || !resourceRef.startsWith('modbus:')) return;
  if (typeof value !== 'number' || !Number.isFinite(value) || Number.isInteger(value)) return;

  const rounded = Number(value.toPrecision(15));
  const text = String(rounded);
  // 保留接近整数的真实变化，以及只会省掉几个有效数字的高精度读数。
  if (Number.isInteger(rounded) || String(value).length - text.length < 6) return;
  const spacing = Number.EPSILON * 2 ** Math.floor(Math.log2(Math.abs(value)));
  return Math.abs(rounded - value) <= spacing ? text : undefined;
}

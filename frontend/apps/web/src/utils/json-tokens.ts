/** JSON 文本的词法单元（去掉空白）：字符串字面量原样、数字 / 字面量原样、标点单字。 */
export const jsonTokens = (text: string): string[] | null => {
  const tokens: string[] = [];
  let index = 0;
  while (index < text.length) {
    const char = text[index];
    if (char === ' ' || char === '\n' || char === '\r' || char === '\t') {
      index += 1;
    } else if ('{}[]:,'.includes(char)) {
      tokens.push(char);
      index += 1;
    } else if (char === '"') {
      let end = index + 1;
      while (end < text.length && text[end] !== '"') end += text[end] === '\\' ? 2 : 1;
      if (end >= text.length) return null;
      tokens.push(text.slice(index, end + 1));
      index = end + 1;
    } else {
      let end = index;
      while (end < text.length && !' \n\r\t{}[]:,"'.includes(text[end])) end += 1;
      tokens.push(text.slice(index, end));
      index = end;
    }
  }
  return tokens;
};

/** Indent JSON objects and arrays without reserializing their original keys, numbers or strings. */
export function formatStructuredJSON(raw: string): string {
  const first = raw.trimStart()[0];
  if (first !== '{' && first !== '[') return raw;
  try {
    JSON.parse(raw);
  } catch {
    return raw;
  }
  const tokens = jsonTokens(raw);
  if (!tokens) return raw;

  let previous = '';
  let depth = 0;
  const parts: string[] = [];
  for (const token of tokens) {
    const closing = token === '}' || token === ']';
    const afterOpen = previous === '{' || previous === '[';
    if (closing) depth--;
    if (previous === ':') parts.push(' ');
    else if (previous === ',' || (closing && !afterOpen) || (afterOpen && !closing)) {
      // Bound whitespace expansion for deeply nested telemetry.
      parts.push('\n', '  '.repeat(Math.min(depth, 24)));
    }
    parts.push(token);
    if (token === '{' || token === '[') depth++;
    previous = token;
  }
  return parts.join('');
}

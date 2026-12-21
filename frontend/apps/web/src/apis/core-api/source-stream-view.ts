export function editSourceDocument(row: Record<string, unknown>) {
  const document = row.document as Record<string, unknown> | undefined;
  const extensions = document?.extensions as Record<string, unknown> | undefined;
  const legacy = extensions?.enterpriseIndustrialLegacy as { endpoint: string; options: unknown } | undefined;
  if (document && extensions && legacy) {
    // The existing protocol editor still edits native typed point options.
    const field = document.protocol === 'knxnet-ip' ? 'knx' : document.protocol === 'bacnet-ip' ? 'bacnet' : String(document.protocol);
    const { enterpriseIndustrialLegacy: _legacy, ...otherExtensions } = extensions;
    const { industrial: _industrial, ...fields } = document;
    row.document = { ...fields, [field]: legacy.options, endpoint: legacy.endpoint, extensions: otherExtensions };
  }
}

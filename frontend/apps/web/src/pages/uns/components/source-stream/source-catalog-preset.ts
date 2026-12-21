/** Catalog presets share an execution protocol. Only compatible client presets label its icon. */
export function sourceCatalogPreset(protocol: string, preset: unknown, role?: unknown): string | undefined {
  if (role === 'server') return;
  if (protocol === 'mqtt' && (preset === 'azure-iot-hub' || preset === 'aws-iot-core' || preset === 'telegraf'))
    return preset;
  if (protocol === 'opcua' && preset === 'sinumerik') return preset;
}

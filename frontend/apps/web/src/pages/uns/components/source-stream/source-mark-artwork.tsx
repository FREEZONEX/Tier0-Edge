import { sourceMark } from './source-marks';

type Props = { id?: string; width?: number | string; height?: number | string };

/** Keep publisher colours readable in both themes. The adjacent Source name labels the mark. */
export function SourceMarkArtwork({ id, width = '100%', height = '100%' }: Props) {
  if (!id || id === 'unknown') return null;
  const mark = sourceMark(id);
  if (!mark) return null;
  if ('designation' in mark) {
    const lines = mark.designation;
    return (
      <svg aria-hidden="true" focusable="false" width={width} height={height} viewBox="0 0 32 24">
        <text
          fill="currentColor"
          textAnchor="middle"
          fontFamily="system-ui, sans-serif"
          fontWeight="700"
          fontSize={lines.length === 1 ? 9 : 8}
        >
          {lines.map((line, index) => (
            <tspan key={line} x="16" y={lines.length === 1 ? 15 : 10 + index * 9}>
              {line}
            </tspan>
          ))}
        </text>
      </svg>
    );
  }
  const crop = mark.crop;
  return (
    <svg aria-hidden="true" focusable="false" width={width} height={height} viewBox="0 0 32 24">
      <rect
        width="32"
        height="24"
        rx="3"
        fill={mark.inverse ? 'var(--ui-t-gray-color-90)' : 'var(--ui-t-white-color)'}
      />
      <svg x="1" y="1" width="30" height="22" viewBox={crop?.[2] || '0 0 30 22'}>
        <image
          href={`/images/protocols/${mark.file}`}
          width={crop?.[0] || 30}
          height={crop?.[1] || 22}
          preserveAspectRatio="xMidYMid meet"
        />
      </svg>
    </svg>
  );
}

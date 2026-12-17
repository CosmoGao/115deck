import { useMemo } from "react";
import { encode } from "uqr";

/**
 * 基于 ISO/IEC 18004（uqr，MIT）真实渲染可扫描矢量二维码。
 * 配色完全依赖 `.deck-qr-box` 语义令牌（浅深主题均保证高对比度深色模块 + 纯白静区）。
 */
export function QRCodeSvg({
  value,
  size = 220,
  label = "115 授权二维码",
}: {
  value: string;
  size?: number;
  label?: string;
}) {
  const { matrixSize, pathData } = useMemo(() => {
    const encoded = encode(value, { ecc: "M", border: 2 });
    const parts: string[] = [];
    for (let y = 0; y < encoded.size; y += 1) {
      const row = encoded.data[y];
      for (let x = 0; x < encoded.size; x += 1) {
        if (row[x]) {
          parts.push(`M${x},${y}h1v1h-1z`);
        }
      }
    }
    return {
      matrixSize: encoded.size,
      pathData: parts.join(""),
    };
  }, [value]);

  return (
    <div className="deck-qr-box">
      <svg
        width={size}
        height={size}
        viewBox={`0 0 ${matrixSize} ${matrixSize}`}
        role="img"
        aria-label={label}
        shapeRendering="crispEdges"
      >
        <path d={pathData} fill="currentColor" />
      </svg>
    </div>
  );
}

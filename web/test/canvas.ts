// jsdom has no canvas: getContext returns null. axe's
// label-content-name-mismatch rule measures text on a canvas to leave icon
// font ligatures out of a control's visible text, and without one the rule
// ends incomplete for every control, which toHaveNoViolations does not count.
// The console draws its icons as SVG and loads no icon font, so this context
// tells axe that no text is a ligature: every glyph draws pixels, and a string
// is as wide as its characters together.

const glyphWidth = 10

// This file is compiled with the Node project (tsconfig.node.json), which
// has no DOM types, so the jsdom class is reached through globalThis.
const { HTMLCanvasElement: canvasElement } = globalThis as unknown as {
  HTMLCanvasElement: { prototype: object }
}

function context(canvas: object) {
  return {
    canvas,
    font: "",
    textAlign: "left",
    textBaseline: "top",
    measureText: (text: string) => ({ width: [...text].length * glyphWidth }),
    fillText: () => {},
    clearRect: () => {},
    getImageData: (_x: number, _y: number, width: number, height: number) => ({
      data: new Uint8ClampedArray(Math.ceil(width) * Math.ceil(height) * 4).fill(255),
    }),
  }
}

Object.defineProperty(canvasElement.prototype, "getContext", {
  configurable: true,
  value(this: object, kind: string) {
    return kind === "2d" ? context(this) : null
  },
})

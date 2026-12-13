// The matchers test/setup.ts registers at runtime, typed for Vitest 5.
//
// jest-dom 8 types its matchers for Vitest 5 itself; the import below brings
// that declaration into the projects that include this file. jest-axe types
// itself against jest, so its matcher is declared here, on Matchers, where
// Vitest 5 expects one.
/* eslint-disable @typescript-eslint/no-unused-vars -- Matchers repeats Vitest's T to merge */
import "@testing-library/jest-dom/vitest"
import "vitest"

declare module "vitest" {
  // A merged declaration repeats Vitest's type parameters exactly, used or not.
  interface Matchers<R extends void | Promise<void> = void | Promise<void>, T = unknown> {
    toHaveNoViolations(): R
  }
}

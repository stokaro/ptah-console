import { render, screen } from "@testing-library/react"
import { axe } from "jest-axe"
import { describe, expect, it } from "vitest"

import { Wordmark } from "./Wordmark"

describe("Wordmark", () => {
  it("shows the name and the caption", async () => {
    const { container } = render(<Wordmark caption="local" />)

    expect(screen.getByText("ptah")).toBeInTheDocument()
    expect(screen.getByText("local")).toBeInTheDocument()
    expect(await axe(container)).toHaveNoViolations()
  })

  it("reads as the name and the caption apart, which a link's label can start with", async () => {
    const { container } = render(
      <a href="/" aria-label="Ptah focus, home">
        <Wordmark caption="focus" />
      </a>
    )

    expect(screen.getByRole("link", { name: "Ptah focus, home" })).toHaveTextContent("ptah focus")
    expect(await axe(container)).toHaveNoViolations()
  })

  it("fails the audit inside a link whose label leaves its text out", async () => {
    const { container } = render(
      <a href="/" aria-label="Ptah Console, home">
        <Wordmark caption="focus" />
      </a>
    )

    const results = await axe(container)
    expect(results.violations.map((violation) => violation.id)).toEqual([
      "label-content-name-mismatch",
    ])
  })

  it("renders a caption as text, never as markup", () => {
    const { container } = render(<Wordmark caption="<script>alert(1)</script>" />)

    expect(screen.getByText("<script>alert(1)</script>")).toBeInTheDocument()
    expect(container.querySelector("script")).toBeNull()
  })
})

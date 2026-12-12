import { cleanup, fireEvent, render, waitFor } from "@testing-library/react"
import { afterEach, expect, test, vi } from "vitest"
import "@testing-library/jest-dom/vitest"
import { FormDialog, TextField } from "./dashboard"

afterEach(cleanup)

// The busy guard is the whole point of the in-flight state: a second submit while the first
// is still running must not call onSubmit again.
test("a submit during an in-flight one does not call onSubmit again", async () => {
  const onSubmit = vi.fn(async () => {
    await new Promise((resolve) => setTimeout(resolve, 100))
  })
  render(<FormDialog title="Demo" submit="Go" onSubmit={onSubmit} onClose={() => {}}>
    <TextField label="Name" name="name" />
  </FormDialog>)
  const form = document.querySelector("form")!
  fireEvent.submit(form)
  expect(onSubmit).toHaveBeenCalledTimes(1)
  // The second submit lands while the first is still in flight.
  fireEvent.submit(form)
  fireEvent.submit(form)
  // The first submit eventually completes and closes the dialog for good.
  await waitFor(() => expect(onSubmit.mock.calls.length).toBeGreaterThan(0), { timeout: 2000 })
  expect(onSubmit).toHaveBeenCalledTimes(1)
})

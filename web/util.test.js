import { test } from 'node:test'
import assert from 'node:assert/strict'
import { nwChange } from './util.js'

const pt = (date, total) => ({ date, total })

test('starts from the last point before the period when one exists', () => {
  // The drop from Feb 1 to Feb 15 stays, and the move into the 1st counts.
  const pts = [pt('2024-01-31', 50000), pt('2024-02-01', 51000), pt('2024-02-15', 49000)]
  assert.equal(nwChange(pts, '2024-02-01', '2024-02-29'), -1000)
})

test('falls back to the first point inside the period when there is no earlier one', () => {
  const pts = [pt('2024-02-01', 51000), pt('2024-02-15', 49000)]
  assert.equal(nwChange(pts, '2024-02-01', '2024-02-29'), -2000)
})

test('a single point in the period still measures the change', () => {
  const pts = [pt('2024-01-31', 50000), pt('2024-02-10', 52500)]
  assert.equal(nwChange(pts, '2024-02-01', '2024-02-29'), 2500)
  // With no earlier point it can only compare the lone point to itself.
  assert.equal(nwChange([pt('2024-02-10', 52500)], '2024-02-01', '2024-02-29'), 0)
})

test('returns null when the period has no points', () => {
  assert.equal(nwChange([pt('2024-01-31', 50000)], '2024-02-01', '2024-02-29'), null)
  assert.equal(nwChange([], '2024-02-01', '2024-02-29'), null)
})
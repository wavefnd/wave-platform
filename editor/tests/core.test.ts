import { describe, expect, it, vi } from 'vitest'

import {
  analyzeDocument,
  browserOffsetToUnicode,
  createTransform,
  normalizeSelection,
  transformSelection,
  unicodeOffsetToBrowser,
  WaveEditorDocument,
  WaveEditorEngine,
  type WaveEditorTransformRequest,
} from '../core'

describe('WaveEditor core', () => {
  it('transforms a browser selection and returns complete metrics', () => {
    const result = transformSelection('Wave editor', 5, 11, 'bold')
    expect(result).toEqual({
      content: 'Wave **editor**', selectionStart: 7, selectionEnd: 13,
      engine: 'javascript', characters: 15, lines: 1, words: 2,
    })
  })

  it('counts Unicode characters independently from UTF-16 browser offsets', () => {
    const content = 'Wave 🌊 언어'
    expect(analyzeDocument(content)).toEqual({ characters: 9, lines: 1, words: 3 })
    expect(browserOffsetToUnicode(content, 7)).toBe(6)
    expect(unicodeOffsetToBrowser(content, 6)).toBe(7)
  })

  it('round-trips every valid browser offset and rejects only split pairs', () => {
    const fixtures: [string, number[]][] = [
      ['', [0]],
      ['abc', [0, 1, 2, 3]],
      ['한é', [0, 1, 2]],
      ['😀B', [0, 2, 3]],
      ['A😀B', [0, 1, 3, 4]],
      ['A😀', [0, 1, 3]],
      ['😀🌊', [0, 2, 4]],
      ['e\u0301', [0, 1, 2]],
      ['\ud800x\udfff', [0, 1, 2, 3]],
    ]
    for (const [content, boundaries] of fixtures) {
      for (let offset = 0; offset <= content.length; offset++) {
        const index = boundaries.indexOf(offset)
        if (index === -1) {
          expect(() => browserOffsetToUnicode(content, offset)).toThrow(RangeError)
          continue
        }
        const native = browserOffsetToUnicode(content, offset)
        expect(native).toBe(index)
        expect(unicodeOffsetToBrowser(content, native)).toBe(offset)
      }
    }
  })

  it.each([[2, 2], [2, 3], [1, 2]])('rejects a split surrogate pair at [%i, %i]', (start, end) => {
    expect(() => normalizeSelection('A😀B', start, end)).toThrow(RangeError)
    expect(() => transformSelection('A😀B', start, end, 'bold')).toThrow(RangeError)
    expect(() => new WaveEditorDocument('A😀B', start, end)).toThrow(RangeError)
  })

  it('formats a whole emoji and keeps the selected UTF-16 offsets', () => {
    const result = transformSelection('A😀B', 1, 3, 'bold')
    expect(result.content).toBe('A**😀**B')
    expect([result.selectionStart, result.selectionEnd]).toEqual([3, 5])
  })

  it('validates selections before delegating to a custom adapter', async () => {
    const request: WaveEditorTransformRequest = { content: 'A😀B', selectionStart: 1, selectionEnd: 3, command: 'bold' }
    const result = { ...transformSelection('A😀B', 1, 3, 'bold'), engine: 'test' }
    const delegate = vi.fn(async (_request: WaveEditorTransformRequest) => result)
    const engine = new WaveEditorEngine({ name: 'test', transform: delegate })
    const transform = createTransform(engine)
    await expect(engine.transform({ ...request, selectionStart: 2 })).rejects.toThrow(RangeError)
    await expect(transform('A😀B', 1, 2, 'bold')).rejects.toThrow(RangeError)
    expect(delegate).not.toHaveBeenCalled()
    await expect(engine.transform(request)).resolves.toBe(result)
    expect(delegate.mock.calls[0][0]).toBe(request)
    await expect(transform('A😀B', 1, 3, 'bold')).resolves.toBe(result)
    expect(delegate).toHaveBeenLastCalledWith(request)
    expect(delegate).toHaveBeenCalledTimes(2)
  })

  it('preserves the current selection and both history stacks after a rejected replacement', () => {
    const document = new WaveEditorDocument('before', 1, 4)
    const initial = document.snapshot
    const current = document.replace('A😀B', 1, 3)
    const next = document.replace('after', 2, 4)
    expect(document.undo()).toEqual(current)
    expect(() => document.replace('🌊', 0, 1)).toThrow(RangeError)
    expect(document.snapshot).toEqual(current)
    expect(document.undo()).toEqual(initial)
    expect(document.canUndo).toBe(false)
    expect(document.redo()).toEqual(current)
    expect(document.redo()).toEqual(next)
    expect(document.canRedo).toBe(false)
  })

  it.each([[-1, 1], [3, 1], [0, 5], [0.5, 1], [0, NaN]])('keeps invalid range errors for [%s, %s]', (start, end) => {
    expect(() => normalizeSelection('Wave', start, end)).toThrow(new RangeError('WaveEditor selection is outside the document.'))
  })

  it('keeps bounded undo and redo history', async () => {
    const document = new WaveEditorDocument('Wave', 0, 4, 2)
    await document.apply('italic')
    expect(document.snapshot.content).toBe('*Wave*')
    expect(document.undo().content).toBe('Wave')
    expect(document.redo().content).toBe('*Wave*')
  })

  it('rejects invalid selections and oversized documents', () => {
    expect(() => transformSelection('Wave', 0, 5, 'bold')).toThrow(RangeError)
    expect(() => analyzeDocument('x'.repeat(200_001))).toThrow(RangeError)
  })
})

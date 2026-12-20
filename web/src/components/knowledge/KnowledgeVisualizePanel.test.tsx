// @vitest-environment jsdom
import { cleanup, render, screen } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'

import { KnowledgeVisualizePanel } from '@/components/knowledge/KnowledgeVisualizePanel'

vi.mock('@/hooks/useDocuments', () => ({
  useVisualizeCSV: () => ({
    data: {
      chart: {
        type: 'bar',
        categories: ['100', '200'],
        series: [{ name: '变化', values: [-3, 2] }],
      },
      table: { headers: ['step', '变化'], rows: [['100', '-3'], ['200', '2']] },
      caption: '示例图注',
      mermaid: 'xychart-beta',
      tikz: '\\begin{axis}',
      matplotlib: 'ax.bar([])',
    },
    mutate: vi.fn(),
  }),
}))

afterEach(cleanup)

it('将正负柱分别绘制在零基线两侧，并保留原 CSV 刻度', () => {
  const { container } = render(<KnowledgeVisualizePanel />)
  const bars = Array.from(container.querySelectorAll('rect[fill="#2563eb"]'))
  const [negative, positive] = bars
  expect(bars).toHaveLength(2)
  expect(Number(negative.getAttribute('height'))).toBeGreaterThan(0)
  expect(Number(positive.getAttribute('height'))).toBeGreaterThan(0)
  const axis = container.querySelector('svg line')
  expect(axis?.getAttribute('y1')).toBe(negative.getAttribute('y'))
  const positiveEnd = Number(positive.getAttribute('y')) + Number(positive.getAttribute('height'))
  expect(positiveEnd).toBeCloseTo(Number(axis?.getAttribute('y1')))
  expect(screen.getAllByText('100')).toHaveLength(2)
  expect(screen.getAllByText('200')).toHaveLength(2)
})

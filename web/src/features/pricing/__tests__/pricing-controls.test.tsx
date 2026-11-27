/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { readFileSync } from 'node:fs'

import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, assert, beforeEach, describe, expect, it, vi } from 'vitest'

import {
  PricingSidebar,
  type PricingSidebarProps,
} from '../components/pricing-sidebar'
import { PricingTable } from '../components/pricing-table'
import {
  PricingToolbar,
  type PricingToolbarProps,
} from '../components/pricing-toolbar'
import { filterByQuotaType } from '../lib/filters'
import type { PricingModel } from '../types'

let style: HTMLStyleElement
let client: QueryClient

beforeEach(() => {
  client = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 } },
  })
  client.setQueryData(['perf-metrics-summary', 24], {
    success: true,
    data: { models: [] },
  })
  style = document.createElement('style')
  style.textContent =
    readFileSync('src/styles/gateway-home.css', 'utf8') +
    readFileSync('src/styles/gateway-catalog.css', 'utf8')
  document.head.append(style)
})

afterEach(() => {
  client.clear()
  style.remove()
  document.documentElement.classList.remove('dark')
})

function toolbarProps(): PricingToolbarProps {
  return {
    sortBy: 'recommended',
    onSortChange: vi.fn(),
    searchInput: '',
    onSearchChange: vi.fn(),
    onClearSearch: vi.fn(),
    priceDisplayMode: 'site',
    onPriceDisplayModeChange: vi.fn(),
    groupFilter: 'premium',
    onGroupChange: vi.fn(),
    groups: ['default', 'premium'],
  }
}

function catalogSidebarProps(): PricingSidebarProps {
  return {
    vendorFilter: 'all',
    groupFilter: 'all',
    onVendorChange: vi.fn(),
    onGroupChange: vi.fn(),
    vendors: [],
    groups: ['default', 'premium'],
    groupRatios: { default: 1, premium: 3 },
    models: [],
  }
}

describe('pricing controls', () => {
  it.each<{
    name: string
    pricing: Partial<PricingModel>
    matches: string[]
  }>([
    { name: 'legacy token pricing', pricing: {}, matches: ['token'] },
    {
      name: 'legacy per-request pricing',
      pricing: { quota_type: 1, model_price: 0.01 },
      matches: ['request'],
    },
    {
      name: 'dynamic fixed pricing with a legacy token quota type',
      pricing: {
        billing_mode: 'tiered_expr',
        billing_expr: 'tier("request", fixed(0.01))',
      },
      matches: ['request'],
    },
    {
      name: 'free dynamic per-request pricing',
      pricing: {
        billing_mode: 'tiered_expr',
        billing_expr: 'v1:tier("free", fixed(0))',
      },
      matches: ['request'],
    },
    {
      name: 'request-dependent fixed tiers with an extra multiplier',
      pricing: {
        billing_mode: 'tiered_expr',
        billing_expr:
          '(param("quality") == "hd" ? tier("hd", fixed(0.02)) : tier("base", fixed(0.01))) * (header("x-fast") == "true" ? 2 : 1)',
      },
      matches: ['request'],
    },
    {
      name: 'mixed pricing across nested time tiers classified only as token-based',
      pricing: {
        billing_mode: 'tiered_expr',
        billing_expr:
          'hour("UTC") < 12 ? (len < 1000 ? tier("short", fixed(0.01)) : tier("long", p * 2 + c * 8)) : tier("night", fixed(0.02))',
      },
      matches: ['token'],
    },
    {
      name: 'mixed pricing overriding a legacy request quota type',
      pricing: {
        quota_type: 1,
        billing_mode: 'tiered_expr',
        billing_expr:
          'len < 1000 ? tier("short", fixed(0.01)) : tier("long", p * 2 + c * 8)',
      },
      matches: ['token'],
    },
    {
      name: 'dynamic token pricing overriding a legacy request quota type',
      pricing: {
        quota_type: 1,
        billing_mode: 'tiered_expr',
        billing_expr: 'tier("base", p * 2 + c * 8)',
      },
      matches: ['token'],
    },
    {
      name: 'token pricing with fixed syntax only in its tier label',
      pricing: {
        billing_mode: 'tiered_expr',
        billing_expr: 'tier("fixed(0.01)", p * 2)',
      },
      matches: ['token'],
    },
    {
      name: 'task usage retaining its separate category',
      pricing: {
        billing_mode: 'tiered_expr',
        billing_expr: 'tier("base", u("seconds") * 0.4)',
        billing_usage_schema: { seconds: { type: 'number', unit: 'second' } },
      },
      matches: ['task'],
    },
    {
      name: 'a plugin model whose ordinary requests pay a token ratio',
      pricing: {
        billing_usage_schema: { seconds: { type: 'number', unit: 'second' } },
        ordinary_pricing: true,
        billing_plugin_variants: [
          {
            plugin_key: 'alpha',
            plugin_name: 'Alpha',
            billing_mode: 'tiered_expr',
            billing_expr: '',
            billing_usage_schema: {
              seconds: { type: 'number', unit: 'second' },
            },
          },
        ],
      },
      matches: ['token'],
    },
    {
      name: 'a plugin model without ordinary requests retaining the task category',
      pricing: {
        billing_usage_schema: { seconds: { type: 'number', unit: 'second' } },
        billing_plugin_variants: [
          {
            plugin_key: 'alpha',
            plugin_name: 'Alpha',
            billing_mode: 'tiered_expr',
            billing_expr: '',
            billing_usage_schema: {
              seconds: { type: 'number', unit: 'second' },
            },
          },
        ],
      },
      matches: ['task'],
    },
    {
      name: 'unparseable dynamic pricing retaining its legacy category',
      pricing: {
        quota_type: 1,
        billing_mode: 'tiered_expr',
        billing_expr: 'tier("request", fixed(',
      },
      matches: ['request'],
    },
  ])(
    'classifies model filters consistently for $name',
    ({ pricing, matches }) => {
      const model: PricingModel = {
        id: 1,
        model_name: 'pricing-model',
        quota_type: 0,
        model_ratio: 1,
        completion_ratio: 1,
        enable_groups: ['default'],
        ...pricing,
      }
      const models = [model]

      for (const quotaType of ['token', 'request', 'task']) {
        const included = matches.includes(quotaType)
        expect(filterByQuotaType(models, quotaType)).toEqual(
          included ? [model] : []
        )
      }
      expect(filterByQuotaType(models, 'all')).toEqual([model])
    }
  )

  it('keeps search and price mode available while catalog filters are loading', () => {
    render(<PricingToolbar {...toolbarProps()} isLoading />)

    expect(screen.getByRole('textbox', { name: 'Search models' })).toBeEnabled()
    expect(screen.getByRole('combobox', { name: 'Group' })).toBeDisabled()
    expect(screen.getByRole('button', { name: 'Site price' })).toBeEnabled()
    expect(screen.getByRole('button', { name: 'Official price' })).toBeEnabled()
  })

  it('uses the same fixed height for the group selector and price switch', () => {
    render(
      <main className='gateway-home gateway-catalog'>
        <PricingToolbar {...toolbarProps()} />
      </main>
    )

    expect(getComputedStyle(screen.getByRole('combobox')).height).toBe('2.5rem')
    expect(
      getComputedStyle(
        screen.getByRole('group', { name: 'Price display mode' })
      ).height
    ).toBe('2.5rem')
  })

  it('keeps page-size options inside the catalog theme and applies a selected page size', async () => {
    const user = userEvent.setup()
    const models: PricingModel[] = Array.from({ length: 21 }, (_, index) => ({
      id: index + 1,
      model_name: `model-${index + 1}`,
      quota_type: 0,
      model_ratio: 1,
      completion_ratio: 1,
      enable_groups: ['default'],
    }))
    render(
      <QueryClientProvider client={client}>
        <main className='gateway-home gateway-catalog'>
          <PricingTable models={models} />
        </main>
      </QueryClientProvider>
    )
    await user.click(screen.getByRole('combobox'))
    const options = await screen.findByRole('listbox')
    expect(screen.getByRole('main')).toContainElement(options)
    await user.click(within(options).getByRole('option', { name: '10' }))
    expect(within(screen.getByRole('table')).getAllByRole('row')).toHaveLength(
      11
    )
    expect(screen.getByRole('combobox')).toHaveTextContent('10')
  })

  it('shows only the available groups in the mobile selector', async () => {
    const user = userEvent.setup()
    render(
      <main className='gateway-home gateway-catalog'>
        <PricingToolbar
          {...toolbarProps()}
          groups={['default', 'premium', 'az-gpt']}
          groupFilter='az-gpt'
        />
      </main>
    )

    const selector = screen.getByRole('combobox', { name: 'Group' })
    expect(selector).toHaveTextContent('az-gpt')
    await user.click(selector)
    const options = await screen.findByRole('listbox')
    expect(
      within(options)
        .getAllByRole('option')
        .map((option) => option.textContent)
    ).toEqual(['az-gpt', 'premium'])
    expect(
      within(options).queryByRole('option', { name: 'default' })
    ).toBeNull()
    expect(screen.queryByRole('complementary')).not.toBeInTheDocument()
    expect(
      screen.queryByRole('button', { name: /Filter/ })
    ).not.toBeInTheDocument()
  })

  it.each([
    ['light', false],
    ['dark', false],
    ['light', true],
    ['dark', true],
  ] as const)(
    'keeps group options in the homepage %s theme when rendered inline: %s',
    async (theme, inline) => {
      document.documentElement.classList.toggle('dark', theme === 'dark')
      if (inline) {
        const original = window.matchMedia
        vi.spyOn(window, 'matchMedia').mockImplementation((query) => ({
          ...original(query),
          matches: query === '(max-width: 640px)' || original(query).matches,
        }))
      }
      const user = userEvent.setup()
      render(
        <main className='gateway-home gateway-catalog'>
          <PricingToolbar {...toolbarProps()} />
        </main>
      )
      const main = screen.getByRole('main')
      await user.click(screen.getByRole('combobox', { name: 'Group' }))
      const listbox = await screen.findByRole('listbox')
      expect(main.contains(listbox)).toBe(inline)
      for (const token of [
        '--background',
        '--foreground',
        '--card',
        '--primary',
      ]) {
        expect(getComputedStyle(listbox).getPropertyValue(token)).toBe(
          getComputedStyle(main).getPropertyValue(token)
        )
      }
    }
  )

  it('stacks group and vendor options in a single column in the sidebar', () => {
    const model: PricingModel = {
      id: 1,
      model_name: 'vendor-model',
      vendor_name: 'Vendor A',
      quota_type: 0,
      model_ratio: 1,
      completion_ratio: 1,
      enable_groups: ['premium'],
    }
    const props = {
      ...catalogSidebarProps(),
      groups: ['premium', 'az-gpt'],
      vendors: [
        { id: 1, name: 'Vendor A' },
        { id: 2, name: 'Vendor B' },
      ],
      models: [model, { ...model, id: 2, vendor_name: 'Vendor B' }],
    }
    render(<PricingSidebar {...props} />)

    for (const name of [/^premium/, /^Vendor A/]) {
      const option = screen.getByRole('button', { name })
      const list = option.parentElement
      assert(list)
      expect(getComputedStyle(list).display).toBe('grid')
      expect(getComputedStyle(list).gridTemplateColumns).toBe('minmax(0, 1fr)')
    }
  })

  it('shows only groups and vendors without the filter summary or reset in the sidebar', () => {
    const props = {
      ...catalogSidebarProps(),
      groupFilter: 'premium',
    }
    render(<PricingSidebar {...props} />)

    const filters = within(screen.getByRole('complementary'))
    expect(
      filters
        .getAllByRole('button', { expanded: true })
        .map((button) => button.textContent)
    ).toEqual(['Groups', 'All Vendors'])
    expect(filters.queryByRole('heading', { name: 'Filter' })).toBeNull()
    expect(
      filters.queryByText('Refine models by provider, group, type, and tags.')
    ).toBeNull()
    expect(filters.queryByText('Filters active')).toBeNull()
    expect(filters.queryByRole('button', { name: 'Reset' })).toBeNull()
  })

  it('hides all and default groups and sorts the remaining groups alphabetically in the sidebar', () => {
    const props = {
      ...catalogSidebarProps(),
      groups: [
        'GLM',
        'codex-pro-10',
        'default',
        'az-gpt',
        'codex-pro-2',
        'deepseek',
        'gemini-ultra',
      ],
      groupRatios: { GLM: 0.5, 'az-gpt': 0.6 },
    }
    render(<PricingSidebar {...props} />)

    const trigger = screen.getByRole('button', { name: 'Groups' })
    const panel = document.querySelector<HTMLElement>(
      `[id="${trigger.getAttribute('aria-controls')}"]`
    )
    assert(panel)
    const groups = within(panel)
    expect(groups.queryByRole('button', { name: 'All Groups' })).toBeNull()
    expect(groups.queryByRole('button', { name: /^default\b/ })).toBeNull()
    expect(groups.getAllByRole('button').map((button) => button.title)).toEqual(
      [
        'az-gpt',
        'codex-pro-2',
        'codex-pro-10',
        'deepseek',
        'gemini-ultra',
        'GLM',
      ]
    )
    expect(groups.getByRole('button', { name: /^GLM\s*x0\.5$/ })).toBeVisible()
  })

  it('omits the group section when default is the only available group', () => {
    render(<PricingSidebar {...catalogSidebarProps()} groups={['default']} />)

    expect(screen.queryByRole('button', { name: 'Groups' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'All Groups' })).toBeNull()
    expect(screen.queryByRole('button', { name: /^default\b/ })).toBeNull()
    expect(
      screen.getByRole('button', { name: /^All Vendors\s*0$/ })
    ).toBeVisible()
  })

  it('counts models per vendor and updates counts when the catalog changes', () => {
    const props = catalogSidebarProps()
    const base: PricingModel = {
      id: 1,
      model_name: 'text-model',
      vendor_name: 'Vendor A',
      quota_type: 0,
      model_ratio: 1,
      completion_ratio: 1,
      enable_groups: ['default'],
    }
    const models: PricingModel[] = [
      base,
      {
        ...base,
        id: 2,
        model_name: 'image-model',
      },
      {
        ...base,
        id: 3,
        model_name: 'task-model',
        vendor_name: 'Vendor B',
      },
    ]
    const sidebarProps = {
      ...props,
      vendors: [
        { id: 1, name: 'Vendor A' },
        { id: 2, name: 'Vendor B' },
      ],
    }
    const { rerender } = render(
      <PricingSidebar {...sidebarProps} models={models} />
    )

    expect(
      screen.getByRole('button', { name: /^All Vendors\s*3$/ })
    ).toBeVisible()
    expect(screen.getByRole('button', { name: /^Vendor A\s*2$/ })).toBeVisible()
    expect(screen.getByRole('button', { name: /^Vendor B\s*1$/ })).toBeVisible()

    rerender(<PricingSidebar {...sidebarProps} models={[models[1]]} />)
    expect(
      screen.getByRole('button', { name: /^All Vendors\s*1$/ })
    ).toBeVisible()
    expect(screen.getByRole('button', { name: /^Vendor A\s*1$/ })).toBeVisible()
    expect(screen.queryByRole('button', { name: /^Vendor B\s*1$/ })).toBeNull()
  })

  it('selects price sorting from the shared dropdown', async () => {
    const props = toolbarProps()
    const user = userEvent.setup()
    render(<PricingToolbar {...props} />)
    await user.click(screen.getByRole('button', { name: 'Recommended' }))
    await user.click(
      screen.getByRole('menuitem', { name: 'Input Price: Low to High' })
    )
    expect(props.onSortChange).toHaveBeenCalledWith('input-price-low')
  })

  it('lists the model order sorts above the name and price sorts', async () => {
    const props = { ...toolbarProps(), sortBy: 'recommended' }
    const user = userEvent.setup()
    render(<PricingToolbar {...props} />)
    await user.click(screen.getByRole('button', { name: 'Recommended' }))
    const [orderGroup, otherGroup] = within(
      await screen.findByRole('menu')
    ).getAllByRole('group')
    expect(
      within(orderGroup)
        .getAllByRole('menuitem')
        .map((item) => item.textContent)
    ).toEqual(['Recommended', 'Most requests', 'Most tokens'])
    expect(within(otherGroup).getAllByRole('menuitem')[0]).toHaveTextContent(
      'Name'
    )
    await user.click(
      within(orderGroup).getByRole('menuitem', { name: 'Most requests' })
    )
    expect(props.onSortChange).toHaveBeenCalledWith('requests')
  })

  it('selects a group from the mobile selector', async () => {
    const props = toolbarProps()
    const user = userEvent.setup()
    const { rerender } = render(
      <PricingToolbar
        {...props}
        groups={['default', 'premium', 'az-gpt']}
        groupFilter='premium'
      />
    )
    const selector = screen.getByRole('combobox', { name: 'Group' })
    expect(selector).toHaveTextContent('premium')
    selector.focus()
    await user.keyboard('{Enter}')
    const options = await screen.findByRole('listbox')
    expect(
      within(options).getByRole('option', { name: 'premium' })
    ).toHaveAttribute('aria-selected', 'true')
    await user.click(within(options).getByRole('option', { name: 'az-gpt' }))
    expect(props.onGroupChange).toHaveBeenCalledWith('az-gpt')
    rerender(
      <PricingToolbar
        {...props}
        groups={['default', 'premium', 'az-gpt']}
        groupFilter='az-gpt'
      />
    )
    expect(selector).toHaveTextContent('az-gpt')
    await waitFor(() => {
      expect(screen.queryByRole('listbox')).not.toBeInTheDocument()
      expect(selector).toHaveAttribute('aria-expanded', 'false')
      expect(selector).toHaveFocus()
    })
  })

  it.each([{ groups: [] }, { groups: ['default'] }])(
    'omits the mobile group selector when $groups contains no public groups',
    (testCase) => {
      render(<PricingToolbar {...toolbarProps()} groups={testCase.groups} />)

      expect(screen.queryByRole('combobox', { name: 'Group' })).toBeNull()
      expect(screen.getByRole('button', { name: 'Site price' })).toBeEnabled()
    }
  )

  it.each(['all', 'missing'])(
    'shows a placeholder instead of a different group when the selected group is %s',
    (groupFilter) => {
      render(<PricingToolbar {...toolbarProps()} groupFilter={groupFilter} />)

      expect(screen.getByRole('combobox', { name: 'Group' })).toHaveTextContent(
        'Group'
      )
    }
  )
})

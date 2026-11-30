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
import type { TOptions } from 'i18next'

export type UpscalePricingBasis = 'scale' | 'output_pixels'

const BRACKETS = {
  scale: [
    { name: '1x', upper: 1 },
    { name: '2x', upper: 2 },
    { name: '3x', upper: 3 },
    { name: '4x', upper: 4 },
  ],
  output_pixels: [
    { name: '420w', upper: 4_200_000 },
    { name: '1680w', upper: 16_800_000 },
    { name: '6720w', upper: 67_200_000 },
    { name: '13440w', upper: 134_400_000 },
  ],
} as const

const BASIS_OPTIONS = ['scale', 'output_pixels'] as const

const CHAIN_PATTERNS = Object.fromEntries(
  BASIS_OPTIONS.map((basis) => {
    const brackets = BRACKETS[basis]
    const chain = brackets
      .map(({ name, upper }, index) => {
        const tier = String.raw`tier\(\s*"${name}"\s*,\s*fixed\(\s*([^()]*)\)\s*\)`
        if (index === brackets.length - 1) return tier
        return String.raw`param\(\s*"${basis}"\s*\)\s*<=\s*${upper}\s*\?\s*${tier}\s*:\s*`
      })
      .join('')
    return [basis, new RegExp(`^${chain}$`)]
  })
)

export function readUpscalePricing(expression: string) {
  for (const basis of BASIS_OPTIONS) {
    const match = CHAIN_PATTERNS[basis].exec(expression.trim())
    if (match) {
      return {
        basis,
        prices: match.slice(1).map((price) => price.trim()),
        brackets: BRACKETS[basis],
      }
    }
  }
  return null
}

export function buildUpscalePricing(
  basis: UpscalePricingBasis,
  prices: string[]
): string {
  const brackets = BRACKETS[basis]
  return brackets
    .map(({ name, upper }, index) => {
      const tier = `tier("${name}", fixed(${prices[index] ?? ''}))`
      return index === brackets.length - 1
        ? tier
        : `param("${basis}") <= ${upper} ? ${tier} :`
    })
    .join('\n')
}

export function formatUpscalePricingBracket(
  basis: UpscalePricingBasis,
  index: number,
  t: (key: string, options?: TOptions) => string,
  language: string
): string {
  const { upper } = BRACKETS[basis][index]
  if (basis === 'scale') return `${upper}×`

  const lower = BRACKETS[basis][index - 1]?.upper
  const chinese = language.toLowerCase().startsWith('zh')
  const unit = chinese ? t('Ten thousand pixels') : t('MP')
  const divisor = chinese ? 10_000 : 1_000_000
  const formatter = new Intl.NumberFormat(
    language === 'zhCN' ? 'zh-CN' : language,
    {
      useGrouping: false,
    }
  )
  const max = formatter.format(upper / divisor)
  if (!lower) return t('≤ {{max}} {{unit}}', { max, unit })
  return t('> {{min}} to ≤ {{max}} {{unit}}', {
    min: formatter.format(lower / divisor),
    max,
    unit,
  })
}

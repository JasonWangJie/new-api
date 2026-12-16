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
import { useTranslation } from 'react-i18next'

import { CopyButton } from '@/components/copy-button'
import { StaticDataTable } from '@/components/data-table'
import { SectionPageLayout } from '@/components/layout'
import { useStatus } from '@/hooks/use-status'

import {
  ASYNC_IMAGE_ENDPOINTS,
  asyncImageGuide,
  type AsyncImageEndpoint,
} from './lib/guide-content'

function GuideEndpointTable(props: {
  endpoints: readonly AsyncImageEndpoint[]
  label: string
}) {
  const { t } = useTranslation()

  return (
    <StaticDataTable
      data={[...props.endpoints]}
      tableProps={{ 'aria-label': props.label }}
      getRowKey={(row) => `${row[0]}:${row[1]}`}
      columns={[
        {
          id: 'method',
          header: t('Method'),
          cell: ([method]) => <code>{method}</code>,
        },
        {
          id: 'path',
          header: t('Endpoint'),
          cell: ([, path]) => (
            <code className='text-xs break-all whitespace-normal'>{path}</code>
          ),
        },
        {
          id: 'protocol',
          header: t('Protocol'),
          cell: ([, , protocol]) => (
            <span className='whitespace-normal'>{protocol}</span>
          ),
        },
        {
          id: 'purpose',
          header: t('Purpose'),
          cell: ([, , , purposeKey]) => (
            <span className='whitespace-normal'>{t(purposeKey)}</span>
          ),
        },
      ]}
    />
  )
}

export function AsyncImageGuide() {
  const { t } = useTranslation()
  const { status } = useStatus()
  const base = (
    typeof status?.server_address === 'string'
      ? status.server_address
      : window.location.origin
  )
    .replace(/\/+$/, '')
    .replace(/\/v1$/, '')
  const sections = asyncImageGuide(base, t)
  return (
    <SectionPageLayout>
      <SectionPageLayout.Title>
        {t('Async Image API Guide')}
      </SectionPageLayout.Title>
      <SectionPageLayout.Actions>
        <CopyButton value={base} size='sm'>
          {t('Copy Base URL')}
        </CopyButton>
      </SectionPageLayout.Actions>
      <SectionPageLayout.Content>
        <div className='grid gap-8 lg:grid-cols-[200px_minmax(0,900px)]'>
          <nav
            aria-label={t('On this page')}
            className='lg:sticky lg:top-2 lg:self-start'
          >
            <p className='text-muted-foreground mb-3 text-xs font-semibold'>
              {t('On this page')}
            </p>
            <ol className='flex flex-wrap gap-x-4 gap-y-2 lg:block lg:space-y-2'>
              {sections.map((section) => (
                <li key={section.id}>
                  <a
                    className='text-muted-foreground hover:text-foreground text-sm underline-offset-4 hover:underline'
                    href={`#image-guide-${section.id}`}
                  >
                    {section.title}
                  </a>
                </li>
              ))}
            </ol>
          </nav>
          <article className='min-w-0 space-y-9 pb-8'>
            <header className='border-b pb-6'>
              <p className='text-muted-foreground mb-2 text-xs font-semibold tracking-widest'>
                new-api · IMAGE &amp; VIDEO API
              </p>
              <h1 className='font-serif text-3xl'>
                {t('Async Image API Guide')}
              </h1>
              <p className='text-muted-foreground mt-3 font-mono text-xs break-all'>
                {base}
              </p>
              <div className='mt-3 space-y-2'>
                <a
                  href='/image-upscale-api-docs'
                  className='text-primary text-sm font-medium underline underline-offset-4'
                >
                  {t('Image upscale API docs')}
                </a>
              </div>
              <p className='text-muted-foreground mt-3 text-sm'>
                {t(
                  "R2 image results use unsigned URLs on the public storage domain. Local storage returns this site's file URLs. Public links remain readable until the stored object is deleted and any cached copies expire."
                )}
              </p>
              <p className='text-muted-foreground mt-3 text-sm'>
                {t(
                  'Image result links may use an external image host. Follow each returned URL without assuming the gateway hostname.'
                )}
              </p>
              <p className='text-muted-foreground mt-3 text-sm'>
                {t(
                  'The gateway can download async image results from public HTTP or HTTPS links without embedded credentials. Each redirect must also point to a public address.'
                )}
              </p>
              <p>
                {t(
                  'Storage channel changes preserve existing image locations. Scheduled cleanup and new manual previews with a storage channel and image age may delete completed results before task or result retention ends. Existing manual previews keep their original rules. Active tasks, library images and published images remain protected.'
                )}
              </p>
              <p>
                {t(
                  'After confirmed image cleanup, queries keep status=succeeded and return result_expired=true with empty data. Task retention and billing stay unchanged; previously returned public URLs may remain cached.'
                )}
              </p>
            </header>
            <GuideEndpointTable
              endpoints={ASYNC_IMAGE_ENDPOINTS}
              label={t('API Endpoints')}
            />
            {sections.map((section) => (
              <section
                key={section.id}
                id={`image-guide-${section.id}`}
                className='scroll-mt-6 space-y-4'
              >
                <h2 className='text-xl font-semibold tracking-tight'>
                  {section.title}
                </h2>
                {section.endpoints && (
                  <GuideEndpointTable
                    endpoints={section.endpoints}
                    label={section.title}
                  />
                )}
                {section.paragraphs.map((paragraph) => (
                  <p
                    key={paragraph}
                    className='text-muted-foreground text-sm leading-7'
                  >
                    {paragraph}
                  </p>
                ))}
                {section.parameters && (
                  <StaticDataTable
                    data={section.parameters}
                    getRowKey={(row) => row[0]}
                    columns={[
                      {
                        id: 'parameter',
                        header: t('Parameter'),
                        cell: (row) => <code>{row[0]}</code>,
                      },
                      {
                        id: 'description',
                        header: t('Description'),
                        cell: (row) => row[1],
                      },
                    ]}
                  />
                )}
                {section.examples.map((example) => (
                  <div
                    key={example.code}
                    role={example.title ? 'group' : undefined}
                    aria-label={example.title}
                    className='bg-muted/40 overflow-hidden rounded-xl border'
                  >
                    <div className='flex flex-wrap items-center justify-end gap-2 border-b px-3 py-2'>
                      {example.title && (
                        <h3 className='min-w-0 flex-1 text-sm font-semibold'>
                          {example.title}
                        </h3>
                      )}
                      <CopyButton
                        value={example.code}
                        size='sm'
                        aria-label={
                          example.title
                            ? t('Copy {{example}}', { example: example.title })
                            : t('Copy example')
                        }
                      >
                        {t('Copy example')}
                      </CopyButton>
                    </div>
                    {example.description && (
                      <p className='text-muted-foreground px-4 pt-4 text-sm leading-7'>
                        {example.description}
                      </p>
                    )}
                    <pre className='overflow-x-auto p-4 font-mono text-xs leading-6'>
                      <code>{example.code}</code>
                    </pre>
                  </div>
                ))}
              </section>
            ))}
          </article>
        </div>
      </SectionPageLayout.Content>
    </SectionPageLayout>
  )
}

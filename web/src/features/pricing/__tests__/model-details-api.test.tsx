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
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { cleanup, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it } from 'vitest'

import { STATUS_QUERY_KEY } from '@/lib/status-query'

import { ModelDetailsApi } from '../components/model-details-api'

afterEach(cleanup)

it('copies a request with the dedicated upscale endpoint and image field', async () => {
  const user = userEvent.setup()
  const client = new QueryClient()
  client.setQueryData(STATUS_QUERY_KEY, {
    server_address: 'https://gateway.example.com',
  })
  const root = createRootRoute()
  const home = createRoute({
    getParentRoute: () => root,
    path: '/',
    component: () => (
      <ModelDetailsApi
        model={{
          id: 1,
          model_name: 'upscale-lanczos',
          quota_type: 0,
          model_ratio: 0,
          completion_ratio: 0,
          enable_groups: ['default'],
          supported_endpoint_types: ['image-upscale'],
        }}
        endpointMap={{
          'image-upscale': {
            path: '/v1/images/upscales_async',
            method: 'POST',
          },
        }}
      />
    ),
  })
  const docs = createRoute({
    getParentRoute: () => root,
    path: '/image-upscale-api-docs',
    component: () => null,
  })
  const router = createRouter({
    routeTree: root.addChildren([home, docs]),
    history: createMemoryHistory({ initialEntries: ['/'] }),
  })
  try {
    await router.load()
    render(
      <QueryClientProvider client={client}>
        <RouterProvider router={router} />
      </QueryClientProvider>
    )
    expect(
      screen.getByRole('link', { name: 'Image upscale API docs' })
    ).toHaveAttribute('href', '/image-upscale-api-docs')
    await user.click(screen.getByRole('button', { name: 'Copy code' }))
    const request = await navigator.clipboard.readText()
    expect(request).toContain(
      'https://gateway.example.com/v1/images/upscales_async'
    )
    expect(request).toContain('"model": "upscale-lanczos"')
    expect(request).toContain('"image": "https://example.com/input.png"')
    expect(request).toContain('"scale": 2')
  } finally {
    client.clear()
  }
})

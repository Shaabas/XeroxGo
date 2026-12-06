import { deploymentEnv, routes, type VercelConfig } from '@vercel/config/v1';

const RENDER_ORIGIN = 'https://xeroxgo-cloud.onrender.com';
const NO_CACHE_HEADERS = [
  {
    key: 'Cache-Control',
    value: 'no-cache, no-store, must-revalidate',
  },
];

const proxyHeaders = {
  'x-xeroxgo-proxy-secret': deploymentEnv('XEROXGO_PROXY_SECRET'),
};

const config: VercelConfig = {
  git: {
    deploymentEnabled: false,
  },
  rewrites: [
    routes.rewrite('/api/:match*', `${RENDER_ORIGIN}/api/:match*`, {
      requestHeaders: proxyHeaders,
    }),
    routes.rewrite('/pay/:match*', `${RENDER_ORIGIN}/pay/:match*`, {
      requestHeaders: proxyHeaders,
    }),
    routes.rewrite('/admin', '/admin.html'),
    routes.rewrite('/admin/:match*', '/admin.html'),
    routes.rewrite('/attendant', '/attendant.html'),
    routes.rewrite('/attendant/:match*', '/attendant.html'),
    routes.rewrite('/k/:kiosk_id', '/'),
    routes.rewrite('/k/:kiosk_id/', '/'),
    routes.rewrite('/healthz', `${RENDER_ORIGIN}/healthz`),
  ],
  headers: [
    routes.header('/admin(.*)', NO_CACHE_HEADERS),
    routes.header('/js/admin.js(.*)', NO_CACHE_HEADERS),
    routes.header('/css/admin.css(.*)', NO_CACHE_HEADERS),
    routes.header('/attendant(.*)', NO_CACHE_HEADERS),
    routes.header('/js/attendant.js(.*)', NO_CACHE_HEADERS),
    routes.header('/css/attendant.css(.*)', NO_CACHE_HEADERS),
    routes.header('/js/portal.js(.*)', NO_CACHE_HEADERS),
    routes.header('/css/portal.css(.*)', NO_CACHE_HEADERS),
    routes.header('/k/(.*)', NO_CACHE_HEADERS),
    routes.header('/', NO_CACHE_HEADERS),
    routes.header('/index.html', NO_CACHE_HEADERS),
    routes.header('/(.*)', [
      {
        key: 'X-Content-Type-Options',
        value: 'nosniff',
      },
      {
        key: 'X-Frame-Options',
        value: 'DENY',
      },
      {
        key: 'Referrer-Policy',
        value: 'strict-origin-when-cross-origin',
      },
      {
        key: 'Permissions-Policy',
        value: 'camera=(), microphone=(), geolocation=()',
      },
      {
        key: 'Content-Security-Policy',
        value:
          "default-src 'self'; script-src 'self' 'unsafe-inline'; worker-src 'self' blob:; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; font-src 'self' https://fonts.gstatic.com; img-src 'self' data: blob: https:; connect-src 'self' https://xeroxgo-cloud.onrender.com wss://xeroxgo-cloud.onrender.com; frame-src 'none'; object-src 'none'; base-uri 'self';",
      },
    ]),
  ],
};

export default config;

import { deploymentEnv, routes, type VercelConfig } from '@vercel/config/v1';

const RENDER_ORIGIN = 'https://xeroxgo-cloud.onrender.com';
const NO_CACHE_HEADERS = {
  'Cache-Control': 'no-cache, no-store, must-revalidate',
};

const proxyHeaders = {
  'x-xeroxgo-proxy-secret': deploymentEnv('XEROXGO_PROXY_SECRET'),
};

const config: VercelConfig = {
  git: {
    deploymentEnabled: false,
  },
  routes: [
    // Security headers on all responses
    {
      src: '/(.*)',
      headers: {
        'X-Content-Type-Options': 'nosniff',
        'X-Frame-Options': 'DENY',
        'Referrer-Policy': 'strict-origin-when-cross-origin',
        'Permissions-Policy': 'camera=(), microphone=(), geolocation=()',
        'Content-Security-Policy':
          "default-src 'self'; script-src 'self' 'unsafe-inline'; worker-src 'self' blob:; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; font-src 'self' https://fonts.gstatic.com; img-src 'self' data: blob: https:; connect-src 'self' https://xeroxgo-cloud.onrender.com wss://xeroxgo-cloud.onrender.com https://ftqtagndujzquonpjmfx.storage.supabase.co/storage/v1/upload/resumable/; frame-src 'none'; object-src 'none'; base-uri 'self';",
      },
      continue: true,
    },
    // No-cache headers for dynamic HTML/JS/CSS portals
    { src: '/login(.*)', headers: NO_CACHE_HEADERS, continue: true },
    { src: '/js/login.js(.*)', headers: NO_CACHE_HEADERS, continue: true },
    { src: '/js/staff_api.js(.*)', headers: NO_CACHE_HEADERS, continue: true },
    { src: '/js/staff_session.js(.*)', headers: NO_CACHE_HEADERS, continue: true },
    { src: '/css/staff_auth.css(.*)', headers: NO_CACHE_HEADERS, continue: true },
    { src: '/admin(.*)', headers: NO_CACHE_HEADERS, continue: true },
    { src: '/js/admin.js(.*)', headers: NO_CACHE_HEADERS, continue: true },
    { src: '/css/admin.css(.*)', headers: NO_CACHE_HEADERS, continue: true },
    { src: '/attendant(.*)', headers: NO_CACHE_HEADERS, continue: true },
    { src: '/js/attendant.js(.*)', headers: NO_CACHE_HEADERS, continue: true },
    { src: '/css/attendant.css(.*)', headers: NO_CACHE_HEADERS, continue: true },
    { src: '/js/portal.js(.*)', headers: NO_CACHE_HEADERS, continue: true },
    { src: '/css/portal.css(.*)', headers: NO_CACHE_HEADERS, continue: true },
    { src: '/k/(.*)', headers: NO_CACHE_HEADERS, continue: true },
    { src: '^/$', headers: NO_CACHE_HEADERS, continue: true },
    { src: '^/index\\.html$', headers: NO_CACHE_HEADERS, continue: true },
    // External API & Pay rewrites with trusted proxy secret
    routes.rewrite('/api/:match*', `${RENDER_ORIGIN}/api/:match*`, {
      requestHeaders: proxyHeaders,
    }),
    routes.rewrite('/pay/:match*', `${RENDER_ORIGIN}/pay/:match*`, {
      requestHeaders: proxyHeaders,
    }),
    {
      src: '^/healthz$',
      dest: `${RENDER_ORIGIN}/healthz`,
    },
    // Block build manifests / config from public static serving
    {
      src: '^/(?:package(?:-lock)?\\.json|vercel\\.ts)$',
      status: 404,
    },
    // Serve static files from filesystem
    { handle: 'filesystem' },
    // Clean-URL portal rewrites
    { src: '^/login(?:/.*)?$', dest: '/login.html' },
    { src: '^/admin(?:/.*)?$', dest: '/admin.html' },
    { src: '^/attendant(?:/.*)?$', dest: '/attendant.html' },
    { src: '^/k/[^/]+/?$', dest: '/index.html' },
  ],
};

export default config;

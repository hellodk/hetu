import type { Metadata } from 'next'
import { Inter, JetBrains_Mono } from 'next/font/google'
import './globals.css'
import { Navigation } from '@/components/Navigation'
import { GlobalSearch } from '@/components/GlobalSearch'
import { ChatWidget } from '@/components/ChatWidget'

// Body (every theme uses Inter for UI copy)
const inter = Inter({
  subsets: ['latin'],
  variable: '--font-inter',
  display: 'swap',
})

// Tabular numbers across both themes
const jetbrainsMono = JetBrains_Mono({
  subsets: ['latin'],
  weight: ['400', '500', '600'],
  variable: '--font-jetbrains-mono',
  display: 'swap',
})

export const dynamic = 'force-dynamic'

export const metadata: Metadata = {
  title: 'Hetu',
  description: 'AI-Powered Kubernetes Cluster Health & Optimization Dashboard',
}

// Space-separated CSS-variable class list for <html>
const fontVars = [
  inter.variable,
  jetbrainsMono.variable,
].join(' ')

export default function RootLayout({
  children,
}: {
  children: React.ReactNode
}) {
  // See previous version for why only NEXT_PUBLIC_API_URL is injected.
  const apiUrl = process.env.NEXT_PUBLIC_API_URL || ''
  // Escape < so an adversarial URL cannot inject </script> inside the inline script block.
  const inlineApiUrl = JSON.stringify(apiUrl).replace(/</g, '\\u003c')

  return (
    <html lang="en" className={fontVars} suppressHydrationWarning>
      <head>
        <script
          dangerouslySetInnerHTML={{
            __html: `
              window.__HETU_API__=${inlineApiUrl};
              (function () {
                // FOUC-safe theme init.
                // ci_theme may be: graphite | calm-signal | auto
                // "auto"   → dark OS prefers-dark ⇒ calm-signal, else graphite.
                // unset    → graphite (system default).
                // Deprecated/legacy values migrate cleanly to the 2 supported themes.
                try {
                  var VALID = ['graphite','calm-signal','auto'];
                  var LEGACY = {
                    light: 'graphite', prism: 'graphite', 'md-light': 'graphite',
                    dark: 'calm-signal', aurora: 'calm-signal', 'md-dark': 'calm-signal',
                    system: 'auto',
                  };
                  var stored = localStorage.getItem('ci_theme');
                  if (stored && LEGACY[stored]) {
                    stored = LEGACY[stored];
                    localStorage.setItem('ci_theme', stored);
                  }
                  if (!stored || VALID.indexOf(stored) === -1) stored = 'graphite';

                  var prefersDark = window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches;
                  var resolved = stored === 'auto'
                    ? (prefersDark ? 'calm-signal' : 'graphite')
                    : stored;

                  document.documentElement.setAttribute('data-theme', resolved);
                  document.documentElement.classList.toggle('dark', resolved !== 'graphite');
                } catch (e) {
                  // SSR / privacy mode — keep the data-theme='graphite' default.
                }
              })();
            `,
          }}
        />
      </head>
      <body className="bg-cluster-bg text-cluster-text min-h-screen">
        {/* Aurora field — glassmorphism backdrop, purely decorative */}
        <div className="aurora-field" aria-hidden="true">
          <span className="aurora-blob" style={{ width: 480, height: 480, top: -140, left: -80 }} />
          <span className="aurora-blob aurora-b2" style={{ width: 440, height: 440, bottom: -160, right: '10%' }} />
          <span className="aurora-blob aurora-b3" style={{ width: 400, height: 400, top: '30%', right: -120 }} />
        </div>
        {/* Skip to main content link for keyboard accessibility */}
        <a href="#main-content" className="skip-link">
          Skip to main content
        </a>
        <Navigation />
        <GlobalSearch />
        <main id="main-content" className="lg:ml-56">
          {children}
        </main>
        <ChatWidget />
      </body>
    </html>
  )
}

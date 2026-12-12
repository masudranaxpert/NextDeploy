import {createRoot} from 'react-dom/client';
import App from './App.tsx';
import './index.css';
import { reloadForNewVersion } from './lib/lazyRetry';
import { AppErrorBoundary } from './components/ui/AppErrorBoundary';

// Vite fires this when a preloaded piece of the app cannot be fetched (the panel was updated while
// this tab was open). Leave default rejection behavior intact so lazyRetry/ErrorBoundary never
// receives `undefined` (React error #306).
window.addEventListener('vite:preloadError', () => {
  reloadForNewVersion();
});

createRoot(document.getElementById('root')!).render(
  <AppErrorBoundary>
    <App />
  </AppErrorBoundary>
);

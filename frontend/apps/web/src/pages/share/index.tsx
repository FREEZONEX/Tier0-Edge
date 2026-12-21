import NotFoundPage from '@/pages/not-found-Page/NotFoundPage';
import './index.scss';
import { getSearchParamsObj } from '@/utils/url-util';

const resolveSafeShareUrl = (rawUrl?: string): string => {
  if (!rawUrl) return '';
  try {
    const decoded = decodeURIComponent(rawUrl).trim();
    if (!decoded || /[\u0000-\u001f\u007f]/.test(decoded)) {
      return '';
    }
    const parsed = new URL(decoded, window.location.origin);
    if ((parsed.protocol !== 'http:' && parsed.protocol !== 'https:') || parsed.origin !== window.location.origin) {
      return '';
    }
    return parsed.toString();
  } catch {
    return '';
  }
};

const Share = () => {
  const { url } = getSearchParamsObj(location?.search) || {};
  const safeUrl = resolveSafeShareUrl(url);

  if (!safeUrl) return <NotFoundPage />;

  return (
    <iframe
      src={safeUrl}
      sandbox="allow-scripts allow-same-origin"
      referrerPolicy="no-referrer"
      style={{ width: '100%', height: '100%', overflow: 'hide' }}
    ></iframe>
  );
};

export default Share;

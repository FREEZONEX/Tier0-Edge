import Cookies from 'js-cookie';
import { logoutApi } from '@/apis/core-api/auth';
import { APP_USER_GUIDE_ROUTES, APP_USER_TIPS_ENABLE, LOGIN_URL, OMC_MODEL } from '@/common-types/constans';
import { beginLaunchpadExplicitLogout } from './launchpad-site';
import { storageOpt } from './storage';

export async function logout(path?: string) {
  beginLaunchpadExplicitLogout();
  await logoutApi();
  Cookies.remove(OMC_MODEL, { path: '/' });
  storageOpt.remove(APP_USER_GUIDE_ROUTES);
  storageOpt.remove(APP_USER_TIPS_ENABLE);
  storageOpt.remove('personInfo');
  window.location.replace(path || LOGIN_URL);
}

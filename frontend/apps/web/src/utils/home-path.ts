import { isRemovedFeaturePath } from './removed-feature-pages';

export const getUserDefaultHomePath = (userInfo?: { homePage?: string }, fallbackPath = '/uns') =>
  isRemovedFeaturePath(userInfo?.homePage) ? fallbackPath : userInfo?.homePage || fallbackPath;

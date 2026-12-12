// Unified NextDeploy Go Backend API Barrel
// Re-exports modular domain APIs under ./api/*

import { appsAndDockerApi, clearEarlyBootstrap } from './api/appsApi';
import { gitAndRegistryApi } from './api/gitAndRegistryApi';
import { backupsAndMigrateApi } from './api/backupsAndMigrateApi';
import { systemAndTokensApi } from './api/systemAndTokensApi';
import { phpApi } from './api/phpApi';
import { caddyApi } from './api/caddyApi';
import { proxyApi } from './api/proxyApi';
import { aiApi } from './api/aiApi';
import { trafficApi } from './api/trafficApi';
import { shieldApi, getCachedShieldNodes, setCachedShieldNodes } from './api/shieldApi';

export {
  clearEarlyBootstrap,
  getCachedShieldNodes,
  setCachedShieldNodes,
};

export {
  type ApiResult,
  type BootstrapData,
  type DomainFormPayload,
  formatSlotPreviewDomain,
  formatWildcardDomain,
  updateDomainWithIp,
  getServerPublicIp,
  setServerPublicIp,
  getPanelId,
  setPanelId,
  shortPanelId,
} from './api/http';

export const backendApi = {
  ...appsAndDockerApi,
  ...phpApi,
  ...proxyApi,
  ...caddyApi,
  ...shieldApi,
  ...gitAndRegistryApi,
  ...backupsAndMigrateApi,
  ...systemAndTokensApi,
  ...aiApi,
  ...trafficApi,
};

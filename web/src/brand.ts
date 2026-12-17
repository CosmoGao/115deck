import brandConfig from "../project-brand.json";

export interface ProjectBrand {
  standardVersion: string;
  nameZh: string;
  nameEn: string;
  shortName: string;
  logoLight: string;
  logoDark: string;
  appIcon: string;
  favicon: string;
}

export const BRAND: ProjectBrand = {
  standardVersion: brandConfig.standardVersion,
  nameZh: brandConfig.nameZh,
  nameEn: brandConfig.nameEn,
  shortName: brandConfig.shortName,
  logoLight: brandConfig.logoLight,
  logoDark: brandConfig.logoDark,
  appIcon: brandConfig.appIcon,
  favicon: brandConfig.favicon,
};

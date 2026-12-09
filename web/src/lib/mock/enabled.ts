// Mock 开关。构建期由 Vite 注入（支持 VITE_MOCK=1 与兼容 NEXT_PUBLIC_MOCK=1）。
export const MOCK = typeof __ARTEX_MOCK__ !== "undefined" ? __ARTEX_MOCK__ : false;

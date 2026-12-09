/// <reference types="vite/client" />

declare const __ARTEX_MOCK__: boolean;

interface ImportMetaEnv {
  readonly VITE_MOCK?: string;
}

interface ImportMeta {
  readonly env: ImportMetaEnv;
}

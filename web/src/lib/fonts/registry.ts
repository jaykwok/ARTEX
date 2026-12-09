export const fontRegistry = {
  geist: { label: "Geist", variable: "--font-geist" },
  geistMono: { label: "Geist Mono", variable: "--font-geist-mono" },
  system: { label: "System UI", variable: "--font-system" },
} as const;

export type FontKey = keyof typeof fontRegistry;

export const fontOptions = (Object.entries(fontRegistry) as [FontKey, { label: string; variable: string }][]).map(
  ([key, f]) => ({
    key,
    label: f.label,
    variable: f.variable,
  }),
);

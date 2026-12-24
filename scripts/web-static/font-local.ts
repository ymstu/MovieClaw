interface LocalFontOptions {
  src?: string;
  variable?: string;
  display?: string;
}

export default function localFont(options: LocalFontOptions) {
  const variable = options?.variable ?? "";
  const className = variable ? `static-${variable.replace(/^--/, "")}` : "";
  return { className, variable: className, style: {} };
}

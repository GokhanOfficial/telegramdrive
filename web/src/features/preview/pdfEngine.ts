// Only reached through the lazily loaded PdfPreview. The worker is a local,
// fingerprinted asset (CSP `worker-src 'self'`) and the library itself is
// imported on first use.
import workerUrl from "pdfjs-dist/legacy/build/pdf.worker.min.mjs?url";

export async function openPdf(url: string) {
  // The legacy build carries polyfills for browsers a few releases old.
  const pdfjs = await import("pdfjs-dist/legacy/build/pdf.mjs");
  pdfjs.GlobalWorkerOptions.workerSrc = workerUrl;
  return pdfjs.getDocument({
    url,
    withCredentials: true,
    // Fetch only the byte ranges the shown pages need. With streaming left on,
    // pdf.js keeps its first request open and pulls in the whole file.
    disableStream: true,
    disableAutoFetch: true,
    rangeChunkSize: 262144,
    // Character maps, standard fonts and image decoders (JBIG2 and JPEG 2000
    // scans), all copied into the build by vite.config.ts.
    cMapUrl: `${__PDFJS_ASSETS__}cmaps/`,
    cMapPacked: true,
    standardFontDataUrl: `${__PDFJS_ASSETS__}standard_fonts/`,
    wasmUrl: `${__PDFJS_ASSETS__}wasm/`,
    iccUrl: `${__PDFJS_ASSETS__}iccs/`,
    // pdf.js 5.7+ removed eval/Function code generation (PostScript runs via Wasm/IR).
    enableXfa: false,
  });
}

export {
  createEbookReaderConfigSession,
  fetchEbookReaderConfig,
  saveEbookReaderConfig,
  saveEbookReaderConfigKeepalive,
  type EbookReaderConfigSession,
} from "./ebookConfigApi";

export {
  createEbookAnnotationSession,
  fetchEbookReaderAnnotations,
  createEbookReaderAnnotation,
  updateEbookReaderAnnotation,
  deleteEbookReaderAnnotation,
  type EbookAnnotationSession,
  type EbookReaderAnnotation,
  type EbookReaderAnnotationInput,
} from "./ebookAnnotationsApi";

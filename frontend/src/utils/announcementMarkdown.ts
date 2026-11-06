import { marked } from 'marked'
import DOMPurify from 'dompurify'

// Shared by public notices, the signed-in bell and popup previews.
export function renderAnnouncementMarkdown(content: string | null | undefined): string {
  if (!content) return ''
  return DOMPurify.sanitize(marked.parse(content, { breaks: true, gfm: true, async: false }))
}

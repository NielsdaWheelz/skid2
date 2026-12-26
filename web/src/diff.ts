import { element } from "./markdown"
import { chrome } from "./transcript"
import type { Wire } from "./wire"

export class Diff {
  private request = 0
  constructor(private wire: Wire, private files: HTMLElement, private patch: HTMLElement,
              private open: (path: string) => void) {}

  async show(sessionId: string, path = "") {
    const request = ++this.request
    const target = path ? this.patch : this.files
    target.replaceChildren()
    if (!sessionId) return
    target.textContent = "Loading changes…"
    try {
      const { diff } = await this.wire.call("Diff", { sessionId, filesOnly: !path, path })
      if (request !== this.request) return
      target.replaceChildren()
      if (!diff?.isGitRepo) return target.append("No git repository")
      if (path) {
        for (const [i, text] of (diff.unifiedDiff ?? "").split("\n").entries()) {
          const line = element("div", "", text.startsWith("+") ? "add" : text.startsWith("-") ? "del" : "")
          line.append(chrome(element("span", String(i + 1))), element("code", text))
          target.append(line)
        }
      } else {
        target.append(element("strong", diff.branch || "Detached HEAD"))
        if (!diff.files?.length) target.append(element("p", "No changes"))
        for (const file of diff.files ?? []) {
          const button = element("button", file.path)
          button.title = String(file.status).replace("DIFF_STATUS_", "")
          button.disabled = !!file.isDir
          button.onclick = () => this.open(file.path!)
          target.append(button)
        }
      }
      if (diff.truncated) target.append(chrome(element("p", "Output truncated")))
    } catch (error) {
      if (request === this.request) target.textContent = String(error)
    }
  }
}

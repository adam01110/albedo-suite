//// The lsp extension's top module (albedo-suite). It exports the
//// constructor the extension registry (`albedo/composition/extensions`)
//// installs, and the registry imports only this module.

import albedo_ext_lsp/extension as lsp
import albedo_sdk/extension

pub fn extension() -> extension.Extension {
  lsp.extension()
}

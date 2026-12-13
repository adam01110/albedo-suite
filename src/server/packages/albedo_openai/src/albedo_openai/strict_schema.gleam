//// OpenAI's strict-mode rules for a tool's JSON schema (albedo-suite). The
//// Responses and Chat Completions encoders claim `strict` only for a schema
//// that meets them; see docs/development.md, "Typed Responses input items".

import gleam/dict.{type Dict}
import gleam/dynamic.{type Dynamic}
import gleam/dynamic/decode
import gleam/json.{type Json}
import gleam/list
import gleam/result
import gleam/set

/// OpenAI's strict mode requires every object level to close
/// `additionalProperties` and to list all of its properties as required. A
/// schema that cannot make that claim is sent as non-strict: the provider
/// rejects such a request outright rather than ignoring the claim.
pub fn satisfied(parameters: Json) -> Bool {
  // A schema that does not round-trip cannot claim strictness.
  case json.parse(json.to_string(parameters), decode.dynamic) {
    Ok(value) -> schema_value(value)
    Error(_) -> False
  }
}

fn schema_value(value: Dynamic) -> Bool {
  case as_dict(value) {
    Ok(fields) -> schema_object(fields)
    Error(_) ->
      case as_list(value) {
        Ok(items) -> list.all(items, schema_value)
        Error(_) -> True
      }
  }
}

fn schema_object(fields: Dict(String, Dynamic)) -> Bool {
  let properties = map_field(fields, "properties")
  let required = strings_field(fields, "required") |> set.from_list
  let object = declares(fields, "object") || !dict.is_empty(properties)
  let closed = is_false_field(fields, "additionalProperties")
  let complete = list.all(dict.keys(properties), set.contains(required, _))
  // Every schema-bearing keyword, so an object that hides behind one of them
  // still has to close additionalProperties and require its properties.
  let children =
    list.flatten([
      dict.values(properties),
      dict.values(map_field(fields, "patternProperties")),
      dict.values(map_field(fields, "dependentSchemas")),
      // Draft-07 `dependencies` mixes schemas with property-name arrays.
      dict.values(map_field(fields, "dependencies")),
      list_field(fields, "anyOf"),
      list_field(fields, "oneOf"),
      list_field(fields, "allOf"),
      list_field(fields, "prefixItems"),
      child_field(fields, "items"),
      child_field(fields, "additionalItems"),
      child_field(fields, "contains"),
      child_field(fields, "additionalProperties"),
      child_field(fields, "unevaluatedItems"),
      child_field(fields, "unevaluatedProperties"),
      child_field(fields, "propertyNames"),
      child_field(fields, "not"),
      child_field(fields, "if"),
      child_field(fields, "then"),
      child_field(fields, "else"),
      dict.values(map_field(fields, "$defs")),
      dict.values(map_field(fields, "definitions")),
    ])
  { !object || { closed && complete } } && list.all(children, schema_value)
}

fn as_dict(value: Dynamic) -> Result(Dict(String, Dynamic), Nil) {
  decode.run(value, decode.dict(decode.string, decode.dynamic))
  |> result.replace_error(Nil)
}

fn as_list(value: Dynamic) -> Result(List(Dynamic), Nil) {
  decode.run(value, decode.list(decode.dynamic)) |> result.replace_error(Nil)
}

fn map_field(
  fields: Dict(String, Dynamic),
  key: String,
) -> Dict(String, Dynamic) {
  dict.get(fields, key)
  |> result.try(as_dict)
  |> result.unwrap(dict.new())
}

fn list_field(fields: Dict(String, Dynamic), key: String) -> List(Dynamic) {
  dict.get(fields, key)
  |> result.try(as_list)
  |> result.unwrap([])
}

fn child_field(fields: Dict(String, Dynamic), key: String) -> List(Dynamic) {
  case dict.get(fields, key) {
    Ok(value) -> [value]
    Error(_) -> []
  }
}

fn strings_field(fields: Dict(String, Dynamic), key: String) -> List(String) {
  case dict.get(fields, key) {
    Ok(value) ->
      decode.run(value, decode.list(decode.string)) |> result.unwrap([])
    Error(_) -> []
  }
}

fn is_false_field(fields: Dict(String, Dynamic), key: String) -> Bool {
  case dict.get(fields, key) {
    Ok(value) -> decode.run(value, decode.bool) == Ok(False)
    Error(_) -> False
  }
}

/// Whether the schema names `kind`, either alone or in a list of types.
fn declares(fields: Dict(String, Dynamic), kind: String) -> Bool {
  case dict.get(fields, "type") {
    Error(_) -> False
    Ok(value) ->
      decode.run(value, decode.string) == Ok(kind)
      || case as_list(value) {
        Ok(types) ->
          list.any(types, fn(one) { decode.run(one, decode.string) == Ok(kind) })
        Error(_) -> False
      }
  }
}

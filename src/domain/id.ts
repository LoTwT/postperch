import { randomUUID } from "node:crypto"

export interface IdGenerator {
  nextId(): string
}

export const randomIdGenerator: IdGenerator = {
  nextId: () => randomUUID(),
}

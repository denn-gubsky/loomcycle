import { knowledgeDocuments } from "./knowledge/documents";
import { knowledgeOntology } from "./knowledge/ontology";
import { knowledgeReview } from "./knowledge/review";
import { knowledgeSync } from "./knowledge/sync";

export const knowledge = { ...knowledgeDocuments, ...knowledgeOntology, ...knowledgeReview, ...knowledgeSync };

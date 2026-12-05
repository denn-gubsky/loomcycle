import { knowledgeDocuments } from "./knowledge/documents";
import { knowledgeOntology } from "./knowledge/ontology";
import { knowledgeReview } from "./knowledge/review";

export const knowledge = { ...knowledgeDocuments, ...knowledgeOntology, ...knowledgeReview };

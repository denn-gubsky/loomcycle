import { knowledgeDocuments } from "./knowledge/documents";
import { knowledgeOntology } from "./knowledge/ontology";
import { knowledgeReview } from "./knowledge/review";
import { knowledgeSync } from "./knowledge/sync";
import { knowledgeStudio } from "./knowledge/studio";

export const knowledge = { ...knowledgeDocuments, ...knowledgeOntology, ...knowledgeReview, ...knowledgeSync, ...knowledgeStudio };
